package objectstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/cache"
	"github.com/bernardoforcillo/drops/cache/memory"
	"github.com/bernardoforcillo/drops/cache/objectstore"
	"github.com/bernardoforcillo/drops/cache/tiered"
	"github.com/bernardoforcillo/drops/storage"
)

type countedStore struct {
	storage.Store
	reads int
}

func (s *countedStore) Get(ctx context.Context, key string) (storage.Object, error) {
	s.reads++
	return s.Store.Get(ctx, key)
}

func TestLayeredResults(t *testing.T) {
	ctx := context.Background()
	files, err := storage.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	disk, err := objectstore.New(files, "results")
	if err != nil {
		t.Fatal(err)
	}
	shared := &countedStore{Store: &storage.Memory{}}
	bucket, err := objectstore.New(shared, "results")
	if err != nil {
		t.Fatal(err)
	}
	ram := memory.New()
	layers := tiered.New(tiered.Options{L1: ram, L2: tiered.New(tiered.Options{L1: disk, L2: bucket})})
	defer layers.Close()
	key := "tenant/duckdb/summary"
	calls := 0
	query := func(context.Context) ([]int, error) { calls++; return []int{42}, nil }
	for i, level := range []cache.Cache{nil, ram, disk, layers} {
		if level != nil {
			if _, err := ram.Delete(ctx, key); err != nil {
				t.Fatal(err)
			}
			if _, err := level.Delete(ctx, key); err != nil {
				t.Fatal(err)
			}
		}
		before := shared.reads
		values, err := cache.LoadJSON(ctx, layers, key, time.Hour, query)
		if err != nil || len(values) != 1 || values[0] != 42 {
			t.Fatalf("got %v, %v", values, err)
		}
		values[0] = 0
		if got, want := shared.reads-before, []int{2, 0, 1, 2}[i]; got != want {
			t.Fatalf("read %d: got %d shared reads, want %d", i, got, want)
		}
	}
	if calls != 2 {
		t.Fatalf("expected two origin reads, got %d", calls)
	}
}

func TestExpiryAndPromotion(t *testing.T) {
	ctx := context.Background()
	store := &countedStore{Store: &storage.Memory{}}
	bucket, err := objectstore.New(store, "results")
	if err != nil {
		t.Fatal(err)
	}
	ram := memory.New()
	layers := tiered.New(tiered.Options{L1: ram, L2: bucket, L1TTL: time.Hour})
	defer layers.Close()
	if err := bucket.Set(ctx, "key", nil, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.Get(ctx, "key"); err != nil {
		t.Fatal(err)
	}
	if ttl, err := ram.TTL(ctx, "key"); err != nil || ttl > time.Minute || ttl <= 0 {
		t.Fatalf("ttl %v, %v", ttl, err)
	}
	if store.reads != 1 {
		t.Fatal("expected one object read")
	}
	if err := bucket.Set(ctx, "expired", nil, -time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := bucket.Get(ctx, "expired"); !errors.Is(err, cache.ErrNotFound) {
		t.Fatal(err)
	}
	if err := bucket.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := bucket.Get(ctx, "key"); !errors.Is(err, cache.ErrClosed) {
		t.Fatal(err)
	}
}
