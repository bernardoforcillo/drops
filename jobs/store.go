// Package jobs runs JSON tasks with delayed delivery, priorities, bounded
// retries and renewable leases. Handlers must tolerate duplicate delivery.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
)

type State string

const (
	Pending State = "pending"
	Running State = "running"
	Done    State = "done"
	Dead    State = "dead"
)

var (
	ErrNotFound = errors.New("jobs: unknown job")
	ErrConflict = errors.New("jobs: record changed")
)

// Job is a snapshot. Due is the next eligible time in Unix milliseconds,
// including the lease deadline for running jobs. Higher priority runs first.
type Job struct {
	ID, Kind                        string
	Payload                         json.RawMessage
	Priority, Attempts, MaxAttempts int
	State                           State
	Due                             int64
	LastError                       string
	Revision                        string
}

// Store is one queue. Next returns the highest priority pending or running
// job due by the given millisecond, or ErrNotFound. Swap atomically replaces
// a record matching the old revision. An empty old revision means insert.
// A stale revision must return ErrConflict. Delete also checks the revision.
// Implementations must be concurrency-safe and return independent snapshots.
type Store interface {
	Load(context.Context, string) (Job, error)
	Next(context.Context, int64) (Job, error)
	Swap(ctx context.Context, oldRevision string, next Job) error
	Delete(ctx context.Context, id, revision string) error
}

// Memory is a nonpersistent Store for local workers and tests.
type Memory struct {
	mu      sync.Mutex
	records map[string]Job
}

func clone(j Job) Job {
	j.Payload = append(json.RawMessage(nil), j.Payload...)
	return j
}

func (m *Memory) Load(ctx context.Context, id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Job{}, err
	}
	j, ok := m.records[id]
	if !ok {
		return Job{}, ErrNotFound
	}
	return clone(j), nil
}

func (m *Memory) Next(ctx context.Context, now int64) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Job{}, err
	}
	var best Job
	for _, j := range m.records {
		if j.Due > now || (j.State != Pending && j.State != Running) {
			continue
		}
		if best.ID == "" || j.Priority > best.Priority || j.Priority == best.Priority && (j.Due < best.Due || j.Due == best.Due && j.ID < best.ID) {
			best = j
		}
	}
	if best.ID == "" {
		return Job{}, ErrNotFound
	}
	return clone(best), nil
}

func (m *Memory) Swap(ctx context.Context, old string, j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.records[j.ID].Revision != old {
		return ErrConflict
	}
	if m.records == nil {
		m.records = make(map[string]Job)
	}
	m.records[j.ID] = clone(j)
	return nil
}

func (m *Memory) Delete(ctx context.Context, id, rev string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if j, ok := m.records[id]; !ok || j.Revision != rev {
		return ErrConflict
	}
	delete(m.records, id)
	return nil
}
