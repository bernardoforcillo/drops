package integration_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

// pgoutputSlot creates a pgoutput slot and a publication over tables,
// and removes both at test end.
func pgoutputSlot(t *testing.T, db *pg.DB, tables ...*pg.Table) (slot, publication string) {
	t.Helper()
	requireLogicalWAL(t, db)
	ctx := context.Background()
	name := strings.ToLower(integration.UniqueName(t, "pgo"))
	_ = pg.DropSlot(ctx, db, name)
	_, _ = db.Exec(ctx, `DROP PUBLICATION IF EXISTS "`+name+`"`)
	for _, stmt := range pg.Publication(name, tables...) {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("publication: %v\n%s", err, stmt)
		}
	}
	if _, err := pg.CreateSlot(ctx, db, name, pg.PluginPgOutput, false); err != nil {
		t.Fatalf("slot: %v", err)
	}
	t.Cleanup(func() {
		_ = pg.DropSlot(context.Background(), db, name)
		_, _ = db.Exec(context.Background(), `DROP PUBLICATION IF EXISTS "`+name+`"`)
	})
	return name, name
}

// The whole path a mirror of several tables takes: pgoutput over a
// replication connection, one LogicalSource, a TableRouter, and one
// DuckDB table per source table. The update that leaves a TOASTed
// value alone must leave the mirrored value alone too.
func TestPGXStreamMirrorsSeveralTablesAndKeepsUnchangedToast(t *testing.T) {
	ctx := context.Background()
	db := openPGX(t)

	docs := pg.NewTable(strings.ToLower(integration.UniqueName(t, "docs")))
	pg.Add(docs, pg.BigInt("id").PrimaryKey())
	pg.Add(docs, pg.Text("title").NotNull())
	pg.Add(docs, pg.Text("body"))
	pg.Add(docs, pg.Integer("views"))
	pg.Add(docs, pg.Timestamp("created_at", true))
	tags := pg.NewTable(strings.ToLower(integration.UniqueName(t, "tags")))
	pg.Add(tags, pg.BigInt("id").PrimaryKey())
	pg.Add(tags, pg.Text("name").NotNull())
	for _, tbl := range []*pg.Table{docs, tags} {
		dropPG(t, db, tbl)
		execPG(t, db, pg.CreateTable(tbl))
	}
	// Out-of-line storage without compression, so a few KB is enough
	// to be TOASTed.
	if _, err := db.Exec(ctx, `ALTER TABLE "`+docs.Name()+`" ALTER COLUMN body SET STORAGE EXTERNAL`); err != nil {
		t.Fatal(err)
	}
	slot, pub := pgoutputSlot(t, db, docs, tags)

	big := strings.Repeat("0123456789abcdef", 1024) // 16 KB
	for _, stmt := range []string{
		`INSERT INTO "` + docs.Name() + `" VALUES (1, 'first', '` + big + `', 1, '2026-01-02 03:04:05+00'), (2, 'second', 'small', 2, NULL)`,
		`INSERT INTO "` + tags.Name() + `" VALUES (10, 'a'), (11, 'b')`,
		`UPDATE "` + docs.Name() + `" SET title = 'renamed', views = 7 WHERE id = 1`, // body unchanged and TOASTed
		`DELETE FROM "` + docs.Name() + `" WHERE id = 2`,
		`UPDATE "` + tags.Name() + `" SET name = 'b2' WHERE id = 11`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
	}

	duck := openDuckDB(t)
	sinks := map[string]mirror.Sink{}
	duckTables := map[string]*duckdb.Table{}
	for _, tbl := range []*pg.Table{docs, tags} {
		dt, err := mirror.DeriveDuckDB(tbl)
		if err != nil {
			t.Fatal(err)
		}
		duckTables[tbl.Name()] = dt
	}
	if _, err := duckdb.Push(ctx, duck, duckdb.NewSchema(duckTables[docs.Name()], duckTables[tags.Name()])); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []*pg.Table{docs, tags} {
		s, err := mirror.NewDuckDBSink(duck, duckTables[tbl.Name()])
		if err != nil {
			t.Fatal(err)
		}
		sinks[tbl.Name()] = s
	}
	router, err := mirror.NewTableRouter(sinks)
	if err != nil {
		t.Fatal(err)
	}

	stream, err := pg.Stream(db, ctx, slot, 0, map[string]string{"publication_names": pub})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	src, err := mirror.NewLogicalSource(stream, mirror.LogicalOptions{
		Tables: map[string]string{docs.Name(): "id", tags.Name(): "id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- src.Run(runCtx) }()

	pump, err := mirror.NewPump(src, router)
	if err != nil {
		t.Fatal(err)
	}
	applied := 0
	deadline := time.Now().Add(20 * time.Second)
	for applied < 7 && time.Now().Before(deadline) {
		n, err := pump.Step(ctx)
		if err != nil {
			t.Fatalf("pump: %v", err)
		}
		applied += n
	}
	if applied != 7 {
		t.Fatalf("applied %d changes, want 7", applied)
	}
	cancel()
	src.Stop()
	if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The last acknowledgement reached the server.
	lag, err := pg.SlotLag(ctx, db, slot)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := pg.CurrentWALLSN(ctx, db)
	if st, _ := pg.SlotStatusOf(ctx, db, slot); st == nil || st.ConfirmedFlushLSN == 0 {
		t.Fatalf("slot never confirmed a position (lag %d at %s)", lag, pg.FormatLSN(cur))
	}

	q := func(sql string) string {
		rows, err := duck.Query(ctx, sql)
		if err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return strings.Join(out, ";")
	}
	got := q(`SELECT concat_ws('|', id, title, length(body), views, epoch(created_at)::BIGINT, _drops_deleted) FROM "` + docs.Name() + `" ORDER BY id`)
	want := fmt.Sprintf("1|renamed|16384|7|%d|false;2|true", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix())
	if got != want {
		t.Errorf("docs mirror = %q, want %q", got, want)
	}
	if b := q(`SELECT body FROM "` + docs.Name() + `" WHERE id = 1`); b != big {
		t.Errorf("body was not kept: %d bytes", len(b))
	}
	if got := q(`SELECT concat_ws('|', id, name) FROM "` + tags.Name() + `" ORDER BY id`); got != "10|a;11|b2" {
		t.Errorf("tags mirror = %q", got)
	}
}
