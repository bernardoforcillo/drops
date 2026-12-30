package olap

import (
	"cmp"
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
)

// Rows cross goroutines in batches, so channel costs are shared by many rows.
const (
	batchRows  = 512
	laneQueue  = 4
	probeRows  = 256
	probeQueue = 2
)

var errStopped = errors.New("olap: worker stopped")

// failure is the error of one row. The earliest one wins, as it would when
// running on a single goroutine.
type failure struct {
	seq int
	err error
}

type crash struct{ value any }

// guard runs a user callback on a worker. A panic is handed to the goroutine
// that started the query, where the caller can recover it.
func guard(run func()) (c *crash) {
	defer func() {
		if value := recover(); value != nil {
			c = &crash{value}
		}
	}()
	run()
	return nil
}

func partitionOf[K comparable](key K, n int) int {
	h, _ := keyHash(key)
	return int(h % uint64(n))
}

// lanes distributes items from one producer to workers that share no state.
// Every item of a lane is processed in order. Workers keep receiving after a
// failure, so the producer never blocks on a stopped lane.
type lanes[E any] struct {
	queues []chan []E
	open   [][]E
	free   chan []E
	wg     sync.WaitGroup
	failed atomic.Bool
	closed bool
	errs   []*failure
	panics []*crash
}

func newLanes[E any](n int, work func(lane int, batch []E) *failure) *lanes[E] {
	l := &lanes[E]{
		queues: make([]chan []E, n), open: make([][]E, n), free: make(chan []E, n*laneQueue),
		errs: make([]*failure, n), panics: make([]*crash, n),
	}
	l.wg.Add(n)
	for lane := range n {
		queue := make(chan []E, laneQueue)
		l.queues[lane] = queue
		go func() {
			defer l.wg.Done()
			stopped := false
			for batch := range queue {
				if !stopped {
					var failed *failure
					crashed := guard(func() { failed = work(lane, batch) })
					if failed != nil || crashed != nil {
						l.errs[lane], l.panics[lane] = failed, crashed
						stopped = true
						l.failed.Store(true)
					}
				}
				select {
				case l.free <- batch[:0]:
				default:
				}
			}
		}()
	}
	return l
}

func (l *lanes[E]) send(lane int, item E) error {
	batch := l.open[lane]
	if batch == nil {
		if l.failed.Load() {
			return errStopped
		}
		select {
		case batch = <-l.free:
		default:
			batch = make([]E, 0, batchRows)
		}
	}
	batch = append(batch, item)
	if len(batch) == batchRows {
		l.queues[lane] <- batch
		batch = nil
	}
	l.open[lane] = batch
	return nil
}

// close processes the remaining rows and waits for the workers. It returns
// the earliest failure and can be called again to clean up.
func (l *lanes[E]) close() error {
	if l.closed {
		return nil
	}
	l.closed = true
	for lane, queue := range l.queues {
		if len(l.open[lane]) > 0 {
			queue <- l.open[lane]
		}
		close(queue)
	}
	l.wg.Wait()
	var first *failure
	for lane := range l.queues {
		if c := l.panics[lane]; c != nil {
			panic(c.value)
		}
		if f := l.errs[lane]; f != nil && (first == nil || f.seq < first.seq) {
			first = f
		}
	}
	if first != nil {
		return first.err
	}
	return nil
}

// fork runs independent tasks and waits for all of them.
func fork(n int, run func(int) error) error {
	errs, panics := make([]error, n), make([]*crash, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func() {
			defer wg.Done()
			panics[i] = guard(func() { errs[i] = run(i) })
		}()
	}
	wg.Wait()
	for i := range n {
		if panics[i] != nil {
			panic(panics[i].value)
		}
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// chargeQuantum bounds the state that all workers together can hold before it
// reaches the budget, whatever the size of a row: one sixteenth of the limit.
func chargeQuantum(limit int64, workers int) int64 {
	if limit == 0 {
		return math.MaxInt64
	}
	return limit / int64(16*workers)
}

type keyed[K comparable, T any] struct {
	key K
	row T
	seq int
}

type groupLane[K comparable, A any] struct {
	positions map[K]int
	groups    slab[retained[K, A]]
	sizes     *sizer[ranked[K, A]]
}

// runParallel gives each worker a disjoint set of keys. States need no merge
// function, and each one sees its rows in input order.
func (p Plan[T, K, A]) runParallel(ctx context.Context, op *operator, sources []Stream[T]) ([]Group[K, A], error) {
	measured := op.budget.MemoryBytes > 0 || op.query.measure
	states := make([]*groupLane[K, A], p.Workers)
	for i := range states {
		states[i] = &groupLane[K, A]{positions: make(map[K]int)}
		if measured {
			states[i].sizes = newSizer[ranked[K, A]](op)
		}
	}
	quantum := chargeQuantum(op.budget.MemoryBytes, p.Workers)
	var count atomic.Int64
	workers := newLanes(p.Workers, func(lane int, batch []keyed[K, T]) *failure {
		if err := ctx.Err(); err != nil {
			return &failure{batch[0].seq, err}
		}
		s := states[lane]
		var delta int64
		for i := range batch {
			item := &batch[i]
			index, ok := s.positions[item.key]
			if !ok {
				if p.MaxGroups > 0 && count.Add(1) > int64(p.MaxGroups) {
					return &failure{item.seq, ErrGroupLimit}
				}
				index = s.groups.push(retained[K, A]{entry: ranked[K, A]{Group: Group[K, A]{Key: item.key}, Ordinal: item.seq}})
				s.positions[item.key] = index
			}
			live := s.groups.at(index)
			if err := p.Add(&live.entry.Group.Value, item.row); err != nil {
				return &failure{item.seq, err}
			}
			if measured {
				size, err := s.sizes.measure(live.entry)
				if err == nil && op.budget.MemoryBytes > 0 && size > op.budget.MemoryBytes {
					err = ErrMemoryBudget
				}
				if err != nil {
					return &failure{item.seq, err}
				}
				delta += size - live.size
				live.size = size
				if delta > quantum {
					if err := op.retain(delta); err != nil {
						return &failure{item.seq, err}
					}
					delta = 0
				}
			}
		}
		if delta != 0 {
			if err := op.retain(delta); err != nil {
				return &failure{batch[len(batch)-1].seq, err}
			}
		}
		return nil
	})
	defer workers.close()
	err := consume(ctx, sources, func(row T) error {
		op.stats.InputRows++
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.Where != nil && !p.Where(row) {
			return nil
		}
		key := p.Key(row)
		return workers.send(partitionOf(key, p.Workers), keyed[K, T]{key, row, int(op.stats.InputRows)})
	})
	if failed := workers.close(); failed != nil {
		return nil, failed
	}
	if err != nil {
		return nil, err
	}

	// Each lane holds its groups in first-seen order. Rank them separately,
	// then merge pairs of sorted runs. Ordinals break ties between runs.
	var order func(a, b *ranked[K, A]) int
	if p.Compare != nil {
		order = func(a, b *ranked[K, A]) int { return p.Compare(a.Group, b.Group) }
	}
	runs := make([][]ranked[K, A], len(states))
	err = fork(len(states), func(i int) error {
		s := states[i]
		states[i] = nil
		s.positions = nil
		var keep func(*ranked[K, A]) bool
		if p.Having != nil {
			keep = func(e *ranked[K, A]) bool { return p.Having(e.Group) }
		}
		var err error
		runs[i], err = selectTop(ctx, s.groups.n, func(i int) *ranked[K, A] { return &s.groups.at(i).entry }, keep, order, p.Limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	before := func(a, b *ranked[K, A]) bool {
		if order != nil {
			if c := order(a, b); c != 0 {
				return c < 0
			}
		}
		return cmp.Less(a.Ordinal, b.Ordinal)
	}
	for len(runs) > 1 {
		next := make([][]ranked[K, A], (len(runs)+1)/2)
		if err := fork(len(next), func(i int) error {
			if 2*i+1 == len(runs) {
				next[i] = runs[2*i]
				return nil
			}
			var err error
			next[i], err = mergeRuns(ctx, runs[2*i], runs[2*i+1], before, p.Limit)
			return err
		}); err != nil {
			return nil, err
		}
		runs = next
	}
	result := make([]Group[K, A], len(runs[0]))
	for i := range result {
		result[i] = runs[0][i].Group
	}
	return result, ctx.Err()
}

func mergeRuns[E any](ctx context.Context, a, b []E, before func(a, b *E) bool, limit int) ([]E, error) {
	n := len(a) + len(b)
	if limit > 0 {
		n = min(n, limit)
	}
	out := make([]E, 0, n)
	for len(out) < n && len(a) > 0 && len(b) > 0 {
		if len(out)%1024 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if before(&b[0], &a[0]) {
			out, b = append(out, b[0]), b[1:]
		} else {
			out, a = append(out, a[0]), a[1:]
		}
	}
	out = append(out, a[:min(len(a), n-len(out))]...)
	return append(out, b[:min(len(b), n-len(out))]...), nil
}

// buildParallel indexes the right input in one map per worker.
func (j Join[L, R, K, O]) buildParallel(ctx context.Context, op *operator, right Stream[R]) ([]*joinIndex[K, R], error) {
	measured := op.budget.MemoryBytes > 0 || op.query.measure
	limit := op.budget.MemoryBytes
	if q := op.query.budget.MemoryBytes; q > 0 && (limit == 0 || q < limit) {
		limit = q
	}
	quantum := chargeQuantum(limit, j.Workers)
	parts := make([]*joinIndex[K, R], j.Workers)
	sizes := make([]*sizer[match[K, R]], j.Workers)
	for i := range parts {
		parts[i] = newJoinIndex[K, R]()
		if measured {
			sizes[i] = newSizer[match[K, R]](op)
		}
	}
	workers := newLanes(j.Workers, func(lane int, batch []keyed[K, R]) *failure {
		if err := ctx.Err(); err != nil {
			return &failure{batch[0].seq, err}
		}
		var delta int64
		for i := range batch {
			item := &batch[i]
			if measured {
				size, err := sizes[lane].measure(match[K, R]{item.key, item.row})
				if err == nil && limit > 0 && size > limit {
					err = ErrMemoryBudget
				}
				if err != nil {
					return &failure{item.seq, err}
				}
				// Charge a row before the index retains it.
				if delta += size; delta > quantum {
					if err := op.retain(delta); err != nil {
						return &failure{item.seq, err}
					}
					delta = 0
				}
			}
			parts[lane].add(item.key, item.row)
		}
		if delta != 0 {
			if err := op.retain(delta); err != nil {
				return &failure{batch[len(batch)-1].seq, err}
			}
		}
		return nil
	})
	defer workers.close()
	err := right(ctx, func(row R) error {
		op.stats.InputRows++
		if err := ctx.Err(); err != nil {
			return err
		}
		key, valid := j.RightKey(row)
		if !valid {
			return nil
		}
		return workers.send(partitionOf(key, j.Workers), keyed[K, R]{key, row, int(op.stats.InputRows)})
	})
	if failed := workers.close(); failed != nil {
		return nil, failed
	}
	return parts, err
}

type probeJob[L, O any] struct {
	left  []L
	out   chan []O
	crash *crash // set before out is closed
}

// streamParallel probes batches on workers. The calling goroutine reads both
// inputs and emits results batch by batch, so the output order is unchanged.
// A full output queue pauses its worker, which bounds a hot key's matches.
func (j Join[L, R, K, O]) streamParallel(ctx context.Context, op *operator, left Stream[L], right Stream[R], visit func(O) error) error {
	parts, err := j.buildParallel(ctx, op, right)
	if err != nil {
		return err
	}
	pendingLimit := 2 * j.Workers
	jobs := make(chan *probeJob[L, O], pendingLimit)
	freeLeft := make(chan []L, pendingLimit)
	freeOut := make(chan []O, pendingLimit*probeQueue)
	quit := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(j.Workers)
	for range j.Workers {
		go func() {
			defer wg.Done()
			for job := range jobs {
				job.crash = guard(func() { j.probe(ctx, parts, job, freeOut, quit) })
				close(job.out)
			}
		}()
	}
	defer func() {
		close(quit)
		close(jobs)
		wg.Wait()
	}()

	var pending []*probeJob[L, O]
	drain := func() error {
		job := pending[0]
		pending = pending[1:]
		for chunk := range job.out {
			for _, row := range chunk {
				if err := ctx.Err(); err != nil {
					return err
				}
				op.stats.OutputRows++
				if err := visit(row); err != nil {
					return err
				}
			}
			select {
			case freeOut <- chunk[:0]:
			default:
			}
		}
		if job.crash != nil {
			panic(job.crash.value)
		}
		select {
		case freeLeft <- job.left[:0]:
		default:
		}
		return ctx.Err()
	}
	var batch []L
	dispatch := func() error {
		if len(pending) == pendingLimit {
			if err := drain(); err != nil {
				return err
			}
		}
		job := &probeJob[L, O]{left: batch, out: make(chan []O, probeQueue)}
		batch = nil
		pending = append(pending, job)
		jobs <- job
		return nil
	}
	stopped := false
	err = left(ctx, func(row L) error {
		op.stats.InputRows++
		if err := ctx.Err(); err != nil {
			stopped = true
			return err
		}
		if batch == nil {
			select {
			case batch = <-freeLeft:
			default:
				batch = make([]L, 0, probeRows)
			}
		}
		batch = append(batch, row)
		if len(batch) == probeRows {
			if err := dispatch(); err != nil {
				stopped = true
				return err
			}
		}
		return nil
	})
	if stopped {
		return err
	}
	// Rows read before a source error still produce their matches.
	if len(batch) > 0 {
		if err := dispatch(); err != nil {
			return err
		}
	}
	for len(pending) > 0 {
		if err := drain(); err != nil {
			return err
		}
	}
	return err
}

func (j Join[L, R, K, O]) probe(ctx context.Context, parts []*joinIndex[K, R], job *probeJob[L, O], free chan []O, quit chan struct{}) {
	var chunk []O
	send := func() bool {
		select {
		case job.out <- chunk:
			chunk = nil
			return true
		case <-quit:
			return false
		}
	}
	emit := func(row O) bool {
		if chunk == nil {
			select {
			case chunk = <-free:
			default:
				chunk = make([]O, 0, probeRows)
			}
		}
		chunk = append(chunk, row)
		return len(chunk) < probeRows || send()
	}
	select {
	case <-quit:
		return
	default:
	}
	for _, row := range job.left {
		if ctx.Err() != nil {
			return
		}
		key, valid := j.LeftKey(row)
		found := false
		if valid {
			part := parts[partitionOf(key, len(parts))]
			if last, ok := part.last[key]; ok {
				found = true
				for at := part.rows.at(last).next; ; {
					match := part.rows.at(at)
					if !emit(j.Project(row, &match.row)) {
						return
					}
					if at == last {
						break
					}
					at = match.next
				}
			}
		}
		if !found && j.LeftOuter && !emit(j.Project(row, nil)) {
			return
		}
	}
	if len(chunk) > 0 {
		send()
	}
}
