package jobs_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/jobs"
	"github.com/bernardoforcillo/drops/jobs/jobstest"
	"github.com/bernardoforcillo/drops/plugin"
)

func TestMemory(t *testing.T) { jobstest.Check(t, &jobs.Memory{}) }

func TestRetryAndDeadLetter(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	q := jobs.Queue{Store: &jobs.Memory{}, Clock: func() time.Time { return now }}
	id, err := q.Enqueue(ctx, "mail", "body", jobs.Options{Key: "a", MaxAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	var calls, failures int
	w := jobs.Worker{Queue: q, OnError: func(error) { failures++ }}
	if err := jobs.Register(&w, "mail", func(_ context.Context, key, body string) error {
		calls++
		if key != id || body != "body" {
			return errors.New("bad payload")
		}
		switch calls {
		case 1:
			return errors.New("retry")
		case 2:
			panic("failed")
		default:
			return nil
		}
	}); err != nil {
		t.Fatal(err)
	}
	step := func(worked bool, state jobs.State, attempts int) {
		t.Helper()
		ok, err := w.Step(ctx)
		if err != nil || ok != worked {
			t.Fatalf("step: %v %v", ok, err)
		}
		j, err := q.Store.Load(ctx, id)
		if err != nil || j.State != state || j.Attempts != attempts {
			t.Fatalf("job: %+v %v", j, err)
		}
	}
	step(true, jobs.Pending, 1)
	step(false, jobs.Pending, 1)
	now = now.Add(time.Second)
	step(true, jobs.Dead, 2)
	step(false, jobs.Dead, 2)
	if err := q.Retry(ctx, id); err != nil {
		t.Fatal(err)
	}
	step(true, jobs.Done, 1)
	if failures != 2 || calls != 3 {
		t.Fatalf("failures %d calls %d", failures, calls)
	}
}

func TestSchedule(t *testing.T) {
	ctx := context.Background()
	q := jobs.Queue{Store: &jobs.Memory{}}
	for _, expr := range []string{"0 25 * * *", "* * * *", "*/0 * * * *", "0 0 1-0 * *", "0 x * * *"} {
		if _, err := q.Cron("x", expr, "run", nil); err == nil {
			t.Fatal(expr)
		}
	}
	schedule, err := q.Cron("weekday", "*/15 8-10 * 1,2 1-5", "report", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 5, 9, 15, 12, 0, time.FixedZone("CET", 3600))
	id, err := schedule.Tick(ctx, now)
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	if got, err := schedule.Tick(ctx, now.Add(time.Second)); err != nil || got != id {
		t.Fatal(got, err)
	}
	if got, err := schedule.Tick(ctx, now.Add(time.Minute)); err != nil || got != "" {
		t.Fatal(got, err)
	}
	if got, err := schedule.Tick(ctx, now.Add(15*time.Minute)); err != nil || got == id || got == "" {
		t.Fatal(got, err)
	}
}

func TestWorkerPluginShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := jobs.Queue{Store: &jobs.Memory{}}
	w := jobs.Worker{Queue: q, Concurrency: 2, Poll: time.Millisecond}
	started := make(chan struct{}, 2)
	var active atomic.Int32
	if err := jobs.Register(&w, "block", func(ctx context.Context, _ string, _ int) error {
		active.Add(1)
		defer active.Add(-1)
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i < 3; i++ {
		id, err := q.Enqueue(ctx, "block", i, jobs.Options{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	var app plugin.App
	if err := app.Use(w.Plugin("jobs")); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if active.Load() != 2 {
		t.Fatal(active.Load())
	}
	if err := app.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if active.Load() != 0 {
		t.Fatal(active.Load())
	}
	for _, id := range ids {
		j, err := q.Store.Load(ctx, id)
		if err != nil || j.State != jobs.Pending || j.Attempts != 0 {
			t.Fatalf("%+v %v", j, err)
		}
	}
}

type observedStore struct {
	jobs.Memory
	renewed chan struct{}
}

func (s *observedStore) Swap(ctx context.Context, rev string, j jobs.Job) error {
	before, _ := s.Load(ctx, j.ID)
	err := s.Memory.Swap(ctx, rev, j)
	if err == nil && j.State == jobs.Running && before.State == jobs.Running && before.Due < j.Due {
		select {
		case s.renewed <- struct{}{}:
		default:
		}
	}
	return err
}

func TestLeaseRenewal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &observedStore{renewed: make(chan struct{}, 1)}
	q := jobs.Queue{Store: store}
	w := jobs.Worker{Queue: q, Lease: 300 * time.Millisecond}
	if err := jobs.Register(&w, "long", func(ctx context.Context, _ string, _ int) error {
		select {
		case <-store.renewed:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}); err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(ctx, "long", 0, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := w.Step(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	j, err := store.Load(ctx, id)
	if err != nil || j.State != jobs.Done {
		t.Fatal(j, err)
	}
}

func ExampleWorker_Step() {
	ctx := context.Background()
	q := jobs.Queue{Store: &jobs.Memory{}}
	w := jobs.Worker{Queue: q}
	err := jobs.Register(&w, "greet", func(_ context.Context, id, name string) error {
		fmt.Println("Hello", name)
		return nil
	})
	if err != nil {
		panic(err)
	}
	if _, err := q.Enqueue(ctx, "greet", "Ada", jobs.Options{}); err != nil {
		panic(err)
	}
	if _, err := w.Step(ctx); err != nil {
		panic(err)
	}
	// Output: Hello Ada
}

func TestExpiredFinalLease(t *testing.T) {
	ctx := context.Background()
	q := jobs.Queue{Store: &jobs.Memory{}}
	j := jobs.Job{ID: "orphan", Kind: "work", Revision: "first", State: jobs.Running, Attempts: 1, MaxAttempts: 1}
	if err := q.Store.Swap(ctx, "", j); err != nil {
		t.Fatal(err)
	}
	var result jobs.Job
	w := jobs.Worker{Queue: q, OnResult: func(got jobs.Job) { result = got }}
	if err := jobs.Register(&w, "work", func(context.Context, string, int) error { return errors.New("unexpected execution") }); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.Step(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if result.State != jobs.Dead || result.Attempts != 1 || result.LastError == "" {
		t.Fatal(result)
	}
}
