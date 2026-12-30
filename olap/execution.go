package olap

import (
	"context"
	"sync"
	"time"
)

// Report describes one execution, including a failed one. Memory is the
// estimated retained state. Disk I/O counts index and value reads and writes, not filesystem
// metadata. Operator durations include time spent in their inputs.
type Report struct {
	Duration        time.Duration
	PeakMemoryBytes int64
	PeakDiskBytes   int64
	Operators       []OperatorStats
}

// OperatorStats describes a single invocation. A join counts both inputs.
// A group counts input rows before Where and output groups after Limit.
type OperatorStats struct {
	Name                    string
	InputRows, OutputRows   int64
	PeakMemoryBytes         int64
	BytesRead, BytesWritten int64
	ReadOps, WriteOps       int64
	SpillFiles              int
	Spilled                 bool
	Duration                time.Duration
}

type executionKey struct{}

type execution struct {
	mu           sync.Mutex // guards memory accounting
	budget       Budget
	measure      bool
	report       Report
	memory, disk int64
	active       []*operator
}

type operator struct {
	query   *execution
	budget  Budget
	stats   OperatorStats
	started time.Time
	held    int64
	spill   func() error
}

func (q *execution) start(name string, budget Budget) *operator {
	op := &operator{query: q, budget: budget, stats: OperatorStats{Name: name}, started: time.Now()}
	q.active = append(q.active, op)
	return op
}

func (op *operator) finish() {
	q := op.query
	q.mu.Lock()
	q.memory -= op.held
	op.held = 0
	q.mu.Unlock()
	op.stats.Duration = time.Since(op.started)
	q.report.Operators = append(q.report.Operators, op.stats)
	q.active = q.active[:len(q.active)-1]
}

// Try to release a live join index before spilling the consuming aggregate.
// A query without storage fails as soon as the combined state is too large.
func (op *operator) retain(delta int64) error {
	q := op.query
	// Eviction re-enters retain. A query that can evict has no workers.
	if !q.budget.spills() {
		q.mu.Lock()
		defer q.mu.Unlock()
	}
	limit := q.budget.MemoryBytes
	if op.budget.MemoryBytes > 0 && delta > op.budget.MemoryBytes-op.held {
		return ErrMemoryBudget
	}
	if limit > 0 && delta > limit-q.memory {
		if q.budget.SpillDir == "" {
			return ErrMemoryBudget
		}
		for _, other := range q.active {
			if other == op || other.spill == nil {
				continue
			}
			if err := other.spill(); err != nil {
				return err
			}
			if delta <= limit-q.memory {
				break
			}
		}
		if delta > limit-q.memory {
			return ErrMemoryBudget
		}
	}
	q.memory += delta
	op.held += delta
	op.stats.PeakMemoryBytes = max(op.stats.PeakMemoryBytes, op.held)
	q.report.PeakMemoryBytes = max(q.report.PeakMemoryBytes, q.memory)
	return nil
}

// Analyze runs the same plan as Run and returns per-operator statistics.
// A nonzero plan budget is shared by all nested joins and the aggregate.
func (p Plan[T, K, A]) Analyze(ctx context.Context, sources ...Stream[T]) ([]Group[K, A], Report, error) {
	q := &execution{budget: p.Budget, measure: true}
	start := time.Now()
	result, err := p.execute(ctx, q, sources)
	q.report.Duration = time.Since(start)
	return result, q.report, err
}

// AnalyzeStream profiles a stream, including joins, without an aggregate.
// The visitor receives rows as they are produced, including before an error.
func AnalyzeStream[T any](ctx context.Context, source Stream[T], visit func(T) error) (Report, error) {
	q := &execution{measure: true}
	start := time.Now()
	err := source(context.WithValue(ctx, executionKey{}, q), visit)
	q.report.Duration = time.Since(start)
	return q.report, err
}
