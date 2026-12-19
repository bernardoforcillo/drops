// Package jobstest provides a shared conformance test for queue adapters.
package jobstest

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/jobs"
)

// Check exercises an isolated, initially empty Store. Use a disposable queue.
func Check(t *testing.T, store jobs.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	now := time.Now()
	q := jobs.Queue{Store: store, Clock: func() time.Time { return now }}
	enqueue := func(value int, opt jobs.Options) string {
		id, err := q.Enqueue(ctx, "test", value, opt)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	later := enqueue(1, jobs.Options{At: now.Add(time.Hour), Priority: 9})
	first := enqueue(2, jobs.Options{Priority: 5, Key: "unique"})
	if id := enqueue(3, jobs.Options{Key: "unique"}); id != first {
		t.Fatal("deduplication failed")
	}
	low := enqueue(4, jobs.Options{})
	j, err := store.Next(ctx, now.UnixMilli())
	if err != nil || j.ID != first || string(j.Payload) != "2" {
		t.Fatalf("first = %+v, %v", j, err)
	}
	if err = store.Delete(ctx, first, "stale"); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale delete = %v", err)
	}
	var won atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			next := j
			next.State = jobs.Running
			next.Due = now.Add(time.Minute).UnixMilli()
			next.Revision = string(rune('a' + i))
			err := store.Swap(ctx, j.Revision, next)
			if err == nil {
				won.Add(1)
			} else if !errors.Is(err, jobs.ErrConflict) {
				t.Errorf("race: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("claim winners: %d", won.Load())
	}
	w := jobs.Worker{Queue: q}
	var ids []string
	if err := jobs.Register(&w, "test", func(_ context.Context, id string, _ int) error {
		ids = append(ids, id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	step := func(want string) {
		t.Helper()
		ok, err := w.Step(ctx)
		if err != nil || !ok || len(ids) != 1 || ids[0] != want {
			t.Fatalf("delivery: %v %v %v, want %s", ok, err, ids, want)
		}
		ids = nil
	}
	step(low)
	if ok, err := w.Step(ctx); ok || err != nil {
		t.Fatalf("early claim: %v %v", ok, err)
	}
	now = now.Add(time.Minute)
	step(first)
	if err := store.Swap(ctx, j.Revision, j); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale finish = %v", err)
	}
	now = now.Add(time.Hour)
	step(later)
	for _, id := range []string{first, low, later} {
		got, err := store.Load(ctx, id)
		if err != nil || got.State != jobs.Done {
			t.Fatalf("terminal job: %+v %v", got, err)
		}
		if err := q.Forget(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(ctx, id); !errors.Is(err, jobs.ErrNotFound) {
			t.Fatalf("forgotten job: %v", err)
		}
	}
}
