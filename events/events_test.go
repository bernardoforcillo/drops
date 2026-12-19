package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/jobs"
)

func TestSnapshotAndFailure(t *testing.T) {
	ctx := context.Background()
	var b events.Bus
	topic := events.Topic[[]int]("items")
	fail := errors.New("subscriber failed")
	var off func()
	var err error
	off, err = topic.Subscribe(&b, "first", func(_ context.Context, id string, v []int) error {
		off()
		v[0] = 8
		return fail
	})
	if err != nil {
		t.Fatal(err)
	}
	var got int
	handler := func(_ context.Context, id string, v []int) error { got = v[0]; return nil }
	if _, err := topic.Subscribe(&b, "first", handler); err == nil {
		t.Fatal("duplicate accepted")
	}
	remove, err := topic.Subscribe(&b, "second", handler)
	if err != nil {
		t.Fatal(err)
	}
	m, err := topic.Publish(ctx, &b, []int{1})
	if !errors.Is(err, fail) || got != 1 {
		t.Fatal(got, err)
	}
	if err := b.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	remove()
	remove()
	if err := b.Publish(ctx, m); !errors.Is(err, events.ErrNoSubscriber) {
		t.Fatal(err)
	}
	m.Data = json.RawMessage("{")
	if err := b.Publish(ctx, m); !errors.Is(err, events.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestQueueRetry(t *testing.T) {
	ctx := context.Background()
	q := events.Queue{Jobs: jobs.Queue{Store: &jobs.Memory{}}}
	worker := jobs.Worker{Queue: q.Jobs, Backoff: func(int) time.Duration { return 0 }}
	var b events.Bus
	if err := events.Register(&worker, &b); err != nil {
		t.Fatal(err)
	}
	topic := events.Topic[int]("count")
	m, err := topic.New(1)
	if err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	// An unhandled event remains eligible for retry.
	if ok, err := worker.Step(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	var delivered string
	_, err = topic.Subscribe(&b, "counter", func(_ context.Context, id string, n int) error {
		delivered = id
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := worker.Step(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := worker.Step(ctx); ok || err != nil {
		t.Fatal(ok, err)
	}
	j, err := q.Jobs.Store.Load(ctx, id)
	if err != nil || j.State != jobs.Done || j.Attempts != 2 || delivered != m.ID {
		t.Fatal(j, err, delivered)
	}
}

func TestConcurrentPublish(t *testing.T) {
	var b events.Bus
	topic := events.Topic[int]("x")
	var count atomic.Int32
	_, err := topic.Subscribe(&b, "count", func(context.Context, string, int) error { count.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := topic.Publish(context.Background(), &b, 1); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if count.Load() != 32 {
		t.Fatal(count.Load())
	}
}
