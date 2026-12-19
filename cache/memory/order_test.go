package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/cache"
)

func TestFIFOAfterPartialSweep(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1, 0)
	c := New(Options{MaxEntries: 5, Clock: func() time.Time { return now }})
	defer c.Close()
	for i, k := range []string{"a", "b", "c", "d", "e"} {
		if err := c.Set(ctx, k, nil, time.Duration(1-i%2)*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Second)
	if ttl, err := c.TTL(ctx, "c"); ttl != 0 || !errors.Is(err, cache.ErrNotFound) {
		t.Fatal(ttl, err)
	}
	if got, err := c.GetMulti(ctx, "a", "b", "c", "d", "e"); err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	c.sweep()
	if c.Len() != 2 || c.head.key != "b" || c.tail.key != "d" {
		t.Fatal("sweep changed live order")
	}
	if err := c.SetMulti(ctx, map[string][]byte{"b": nil, "f": nil, "g": nil, "h": nil}, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, "i", nil, 0); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.Exists(ctx, "b"); ok {
		t.Fatal("overwrite changed FIFO position")
	}
	if n, err := c.Delete(ctx, "i", "d", "g", "g"); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if n, err := c.Delete(ctx, "f", "h"); err != nil || n != 2 || c.head != nil || c.tail != nil {
		t.Fatal(n, err)
	}
}

func TestUnboundedNeedsNoFIFO(t *testing.T) {
	c := New()
	defer c.Close()
	if err := c.Set(context.Background(), "a", nil, 0); err != nil {
		t.Fatal(err)
	}
	if c.head != nil || c.tail != nil || c.entries["a"].position != nil {
		t.Fatal("unbounded cache allocated FIFO")
	}
}
