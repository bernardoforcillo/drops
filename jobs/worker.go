package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bernardoforcillo/drops/plugin"
)

// Worker should have handlers for every kind in its queue. Configure it
// before running. Concurrency defaults to one. Callbacks may run concurrently.
type Worker struct {
	Queue       Queue
	Concurrency int
	Lease, Poll time.Duration // defaults to one minute and 250ms
	Backoff     func(attempt int) time.Duration
	OnError     func(error)
	OnResult    func(Job) // after a persisted retry, dead letter or completion
	handlers    map[string]func(context.Context, Job) error
}

// Register decodes a JSON payload before invoking the typed handler.
// Use the job ID as the idempotency key for external effects.
func Register[T any](w *Worker, kind string, fn func(context.Context, string, T) error) error {
	if kind == "" || fn == nil || w.handlers[kind] != nil {
		return fmt.Errorf("jobs: invalid or duplicate handler %q", kind)
	}
	if w.handlers == nil {
		w.handlers = make(map[string]func(context.Context, Job) error)
	}
	w.handlers[kind] = func(ctx context.Context, j Job) error {
		var v T
		if err := json.Unmarshal(j.Payload, &v); err != nil {
			return err
		}
		return fn(ctx, j.ID, v)
	}
	return nil
}

func (w Worker) validate() error {
	if w.Queue.Store == nil || len(w.handlers) == 0 || w.Concurrency < 0 || w.Poll < 0 || (w.Lease != 0 && w.Lease < 3*time.Millisecond) {
		return errors.New("jobs: missing store or handlers, or invalid worker settings")
	}
	return nil
}

func (w Worker) invoke(ctx context.Context, j Job) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("jobs: handler panic: %v", v)
		}
	}()
	fn := w.handlers[j.Kind]
	if fn == nil {
		return fmt.Errorf("jobs: unregistered kind %q", j.Kind)
	}
	return fn(ctx, j)
}

// Step claims at most one job. Handler failures are recorded in the store
// and reported via OnError. Returned errors indicate infrastructure failure.
func (w Worker) Step(ctx context.Context) (bool, error) {
	if err := w.validate(); err != nil {
		return false, err
	}
	if w.Lease == 0 {
		w.Lease = time.Minute
	}
	q := w.Queue
	j, err := q.Store.Next(ctx, q.now().UnixMilli())
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if j.Attempts >= j.MaxAttempts {
		j.State, j.LastError = Dead, "lease expired on final attempt"
		err = q.save(ctx, &j)
		if errors.Is(err, ErrConflict) {
			return false, nil
		}
		if err == nil && w.OnResult != nil {
			w.OnResult(clone(j))
		}
		return err == nil, err
	}
	j.Attempts++
	j.State, j.Due = Running, q.now().Add(w.Lease).UnixMilli()
	if err = q.save(ctx, &j); errors.Is(err, ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	run, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func(snapshot Job) { result <- w.invoke(run, snapshot) }(j)
	ticker := time.NewTicker(w.Lease / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if ctx.Err() != nil {
				continue
			}
			j.Due = q.now().Add(w.Lease).UnixMilli()
			refresh, stop := context.WithTimeout(ctx, w.Lease/3)
			err = q.save(refresh, &j)
			stop()
			if err != nil {
				cancel()
				// Wait for the handler and preserve failures beyond the expected cancellation.
				if failure := <-result; failure != nil && !errors.Is(failure, context.Canceled) {
					err = errors.Join(err, failure)
				}
				return true, fmt.Errorf("jobs: renew %s: %w", j.ID, err)
			}
		case failure := <-result:
			return true, w.finish(ctx, j, failure)
		}
	}
}

func (w Worker) finish(ctx context.Context, j Job, failure error) error {
	q := w.Queue
	j.State, j.LastError = Done, ""
	if failure != nil {
		j.LastError = failure.Error()
		switch {
		case ctx.Err() != nil && errors.Is(failure, ctx.Err()):
			j.Attempts--
			j.State, j.Due = Pending, q.now().UnixMilli()
		case j.Attempts >= j.MaxAttempts:
			j.State = Dead
		default:
			delay := time.Second << min(j.Attempts-1, 10)
			if w.Backoff != nil {
				delay = w.Backoff(j.Attempts)
			}
			j.State, j.Due = Pending, q.now().Add(delay).UnixMilli()
		}
	}
	// Finish a canceled handler under a separate, bounded shutdown deadline.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := q.save(cleanup, &j)
	if err == nil && w.OnResult != nil {
		w.OnResult(clone(j))
	}
	if failure != nil && w.OnError != nil {
		w.OnError(fmt.Errorf("job %s: %w", j.ID, failure))
	}
	return err
}

// Run polls until cancellation, joining all handlers before returning.
// Transient store failures are reported through OnError and retried.
func (w Worker) Run(ctx context.Context) error {
	if err := w.validate(); err != nil {
		return err
	}
	if w.Poll == 0 {
		w.Poll = 250 * time.Millisecond
	}
	var wg sync.WaitGroup
	for i := 0; i < max(1, w.Concurrency); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				worked, err := w.Step(ctx)
				if err != nil && w.OnError != nil {
					w.OnError(err)
				}
				if worked && err == nil {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(w.Poll):
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

// Plugin binds a worker pool to an application lifecycle. Its health check
// reads the queue without claiming a job. Register the returned value once.
func (w Worker) Plugin(name string, requires ...string) plugin.Plugin {
	p := plugin.Background(name, func(ctx context.Context) { _ = w.Run(ctx) }, requires...)
	start, check := p.Start, p.Check
	p.Start = func(ctx context.Context) error {
		if err := w.validate(); err != nil {
			return err
		}
		return start(ctx)
	}
	p.Check = func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		_, err := w.Queue.Store.Next(ctx, w.Queue.now().UnixMilli())
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	return p
}
