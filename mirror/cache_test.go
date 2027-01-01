package mirror_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/cache"
	"github.com/bernardoforcillo/drops/cache/memory"
	"github.com/bernardoforcillo/drops/engine"
	"github.com/bernardoforcillo/drops/mirror"
	"github.com/bernardoforcillo/drops/pg"
)

type invalidationBackend struct {
	cache.Cache
	deletes [][]string
	fail    error
}

func (b *invalidationBackend) Delete(ctx context.Context, keys ...string) (int, error) {
	b.deletes = append(b.deletes, keys)
	if b.fail != nil {
		return 0, b.fail
	}
	return b.Cache.Delete(ctx, keys...)
}

func TestCacheSinkInvalidatesEachTableOnce(t *testing.T) {
	ctx := context.Background()
	backend := &invalidationBackend{Cache: memory.New(memory.Options{})}
	t.Cleanup(func() { _ = backend.Close() })
	sink, err := mirror.NewCacheSink(engine.NewResultCache(backend, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	changes := []mirror.Change{
		{Table: "sales.orders", Op: mirror.OpInsert},
		{Table: "sales.orders", Op: mirror.OpUpdate, Unchanged: []string{"body"}},
		{Table: "orders", Op: mirror.OpDelete},
		{Table: "items", Op: mirror.OpDelete},
	}
	if err := sink.Apply(ctx, changes); err != nil {
		t.Fatal(err)
	}
	want := []string{"sales.orders", "orders", "items"}
	if len(backend.deletes) != len(want) {
		t.Fatalf("deletes = %v, want one per table", backend.deletes)
	}
	for i, table := range want {
		keys := []string{engine.TableTopic(table).String(), engine.UnscopedTopic(table).String()}
		if !slices.Equal(backend.deletes[i], keys) {
			t.Errorf("deleted %v, want %v", backend.deletes[i], keys)
		}
	}
}

func TestCacheSinkRejectsMissingTableBeforeInvalidating(t *testing.T) {
	if _, err := mirror.NewCacheSink(nil); err == nil {
		t.Fatal("accepted a nil cache")
	}
	backend := &invalidationBackend{Cache: memory.New(memory.Options{})}
	t.Cleanup(func() { _ = backend.Close() })
	sink, err := mirror.NewCacheSink(engine.NewResultCache(backend, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Apply(context.Background(), []mirror.Change{{Table: "orders"}, {}}); err == nil {
		t.Fatal("accepted an unnamed change")
	}
	if len(backend.deletes) != 0 {
		t.Fatalf("partially invalidated an invalid batch: %v", backend.deletes)
	}
}

func TestCacheSinkRetriesBeforeAcknowledgingLaterTransactions(t *testing.T) {
	ctx := context.Background()
	stream := newPushStream()
	src, stop := newSource(t, stream, mirror.LogicalOptions{
		Tables: map[string]string{"orders": "id", "items": "id"},
	})
	defer stop()
	stream.tx(10, row("orders", pg.OpUpdate, map[string]any{"id": int64(1)}))
	stream.tx(20, row("items", pg.OpDelete, map[string]any{"id": int64(2)}))
	stream.waitForReads(t, 7)

	unavailable := errors.New("cache unavailable")
	backend := &invalidationBackend{Cache: memory.New(memory.Options{}), fail: unavailable}
	t.Cleanup(func() { _ = backend.Close() })
	sink, err := mirror.NewCacheSink(engine.NewResultCache(backend, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pump, err := mirror.NewPump(src, sink)
	if err != nil {
		t.Fatal(err)
	}
	pump.WithBatch(1)
	if _, err := pump.Step(ctx); !errors.Is(err, unavailable) {
		t.Fatalf("expected cache error, got %v", err)
	}
	if got := stream.ackedLSNs(); len(got) != 0 {
		t.Fatalf("acknowledged failed batch: %v", got)
	}
	backend.fail = nil
	want := []uint64{10, 20}
	for i, lsn := range want {
		if n, err := pump.Step(ctx); err != nil || n != 1 {
			t.Fatalf("step at %d: %d changes, %v", lsn, n, err)
		}
		got := stream.ackedLSNs()
		if !slices.Equal(got, want[:i+1]) {
			t.Fatalf("acknowledged %v, want last LSN %d", got, lsn)
		}
	}
	if len(backend.deletes) != 3 || !slices.Equal(backend.deletes[0], backend.deletes[1]) {
		t.Fatalf("expected a retry of the first invalidation, got %v", backend.deletes)
	}
}
