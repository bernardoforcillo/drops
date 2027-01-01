package integration_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/cache/redis"
	"github.com/bernardoforcillo/drops/engine"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

// The reader and the WAL consumer have independent Redis connections and
// no shared Go state. The only signal between them is the shared cache.
func TestPGXCacheInvalidationAcrossProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := openPGX(t)
	addr := integration.DSN(t, integration.EnvRedis)
	if slot := os.Getenv("DROPS_TEST_CACHE_SLOT"); slot != "" {
		consumeCacheChanges(t, ctx, db, slot, os.Getenv("DROPS_TEST_CACHE_TABLE"),
			addr, os.Getenv("DROPS_TEST_CACHE_PREFIX"))
		return
	}

	prefix := fmt.Sprintf("pg-cache-%d/", time.Now().UnixNano())
	backend := redis.New(redis.Options{Addr: addr, KeyPrefix: prefix})
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	results := engine.NewResultCache(backend, time.Minute)
	table := func(prefix string) *pg.Table {
		tbl := pg.NewTable(strings.ToLower(integration.UniqueName(t, prefix)))
		pg.Add(tbl, pg.BigInt("id").PrimaryKey())
		pg.Add(tbl, pg.Text("note").NotNull())
		dropPG(t, db, tbl)
		execPG(t, db, pg.CreateTable(tbl))
		if _, err := db.Exec(ctx, `INSERT INTO "`+tbl.Name()+`" VALUES (1, 'old'), (2, 'old')`); err != nil {
			t.Fatal(err)
		}
		return tbl
	}
	orders, other := table("orders"), table("other")
	slot, _ := pgoutputSlot(t, db, orders)
	t.Cleanup(func() { _ = results.InvalidateTable(context.Background(), orders.Name()) })
	t.Cleanup(func() { _ = results.InvalidateTable(context.Background(), other.Name()) })

	read := func(tbl *pg.Table, want string) {
		t.Helper()
		var rows []cachedItem
		if err := db.Select().From(tbl).Cached(results).All(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("%s: got %d rows", tbl.Name(), len(rows))
		}
		for _, row := range rows {
			if row.Note == nil || *row.Note != want {
				t.Fatalf("%s: unexpected row %+v, want note %q", tbl.Name(), row, want)
			}
		}
	}
	for _, tbl := range []*pg.Table{orders, other} {
		read(tbl, "old")
		read(tbl, "old")
		if got := results.Stats()[tbl.Name()]; got.Hits != 1 || got.Misses != 1 {
			t.Fatalf("%s: cache did not warm: %+v", tbl.Name(), got)
		}
	}

	// Direct SQL bypasses entity invalidation. The slot keeps the commit
	// until the child starts, so the test needs no sleeps or readiness race.
	if _, err := db.Exec(ctx, `UPDATE "`+orders.Name()+`" SET note = 'new'`); err != nil {
		t.Fatal(err)
	}
	read(orders, "old")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := osexec.CommandContext(ctx, binary, "-test.run=^TestPGXCacheInvalidationAcrossProcesses$", "-test.v")
	cmd.Env = append(os.Environ(), "DROPS_TEST_CACHE_SLOT="+slot,
		"DROPS_TEST_CACHE_TABLE="+orders.Name(), "DROPS_TEST_CACHE_PREFIX="+prefix)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("WAL consumer: %v\n%s", err, output)
	}

	read(orders, "new")
	read(orders, "new")
	read(other, "old")
	stats := results.Stats()
	if got := stats[orders.Name()]; got.Hits != 3 || got.Misses != 2 {
		t.Fatalf("expected one fresh read followed by a hit: %+v", got)
	}
	if got := stats[other.Name()]; got.Hits != 2 || got.Misses != 1 {
		t.Fatalf("unrelated table was invalidated: %+v", got)
	}
}

func consumeCacheChanges(t *testing.T, ctx context.Context, db *pg.DB, slot, table, addr, prefix string) {
	t.Helper()
	backend := redis.New(redis.Options{Addr: addr, KeyPrefix: prefix})
	t.Cleanup(func() { _ = backend.Close() })
	sink, err := mirror.NewCacheSink(engine.NewResultCache(backend, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// The fixture uses the same name for the publication and the slot.
	stream, err := pg.Stream(db, ctx, slot, 0, map[string]string{"publication_names": slot})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stream.Close(); err != nil {
			t.Error(err)
		}
	})
	src, err := mirror.NewLogicalSource(stream, mirror.LogicalOptions{
		Tables: map[string]string{"public." + table: "id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pump, err := mirror.NewPump(src, sink)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- src.Run(runCtx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("WAL reader: %v", err)
		}
	}()
	for applied := 0; applied < 2; {
		n, err := pump.Step(ctx)
		if err != nil {
			t.Fatal(err)
		}
		applied += n
	}
}
