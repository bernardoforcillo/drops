package events

import (
	"context"
	"errors"

	"github.com/bernardoforcillo/drops/jobs"
)

const jobKind = "drops.events.v1"

// Queue publishes one durable delivery per message ID in a Jobs queue.
// A producer can use a jobs.SQL bound to the current transaction.
type Queue struct {
	Jobs        jobs.Queue
	MaxAttempts int
}

func (q Queue) Publish(ctx context.Context, m Message) error {
	_, err := q.Enqueue(ctx, m)
	return err
}

// Enqueue additionally returns the job ID for inspecting or retrying delivery.
func (q Queue) Enqueue(ctx context.Context, m Message) (string, error) {
	if err := m.Validate(); err != nil {
		return "", err
	}
	return q.Jobs.Enqueue(ctx, jobKind, m, jobs.Options{Key: m.ID, MaxAttempts: q.MaxAttempts})
}

// Register installs a delivery handler before starting a worker or its
// Plugin. A failed delivery retries the whole destination, including any
// subscribers that succeeded. Use separate queues for independent retries.
func Register(worker *jobs.Worker, dest Publisher) error {
	if worker == nil || dest == nil {
		return errors.New("events: worker and destination required")
	}
	return jobs.Register(worker, jobKind, func(ctx context.Context, _ string, m Message) error {
		if err := m.Validate(); err != nil {
			return err
		}
		return dest.Publish(ctx, m)
	})
}
