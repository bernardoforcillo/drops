// Package olap joins and aggregates typed streams in Go.
//
// Use [FromRows] for a Drops query or Iceberg scan and [FromSlice] for
// in-memory values. A [Join] indexes the right input and streams the
// left. [Reduce] computes a single value. A [Plan] groups rows, filters
// groups and ranks the result. Each run reads its inputs again.
//
// The zero [Budget] uses memory. Set MemoryBytes to bound estimated
// retained state and SpillDir to allow temporary files on overflow.
// The plan shares its budget with nested joins. Use [Plan.Analyze] to
// inspect the peak state and disk I/O of the same execution.
package olap

import (
	"context"
	"errors"
	"slices"
	"sort"

	"github.com/bernardoforcillo/drops"
)

// Stream visits values in source order. Implementations stop at the first
// error and release their resources before returning.
type Stream[T any] func(context.Context, func(T) error) error

// FromSlice exposes in-memory rows (including non-SQL search results).
func FromSlice[T any](rows []T) Stream[T] {
	return func(ctx context.Context, visit func(T) error) error {
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(row); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
}

// FromRows binds a projection to any Drops RowSource, including a SELECT
// builder or an Iceberg scan.
func FromRows[T any](source drops.RowSource) Stream[T] {
	return func(ctx context.Context, visit func(T) error) error {
		return drops.Each(ctx, source, visit)
	}
}

// Reduce folds a stream into a single state. No partial state is returned
// on failure. The reducer owns its state and defines its null semantics.
func Reduce[T, A any](ctx context.Context, source Stream[T], initial A, add func(*A, T) error) (A, error) {
	state := initial
	err := source(ctx, func(row T) error { return add(&state, row) })
	if err != nil {
		var zero A
		return zero, err
	}
	return state, nil
}

// Group holds one key and its accumulated state.
type Group[K comparable, A any] struct {
	Key   K
	Value A
}

// GroupBy accumulates one state per distinct key, in first-seen order.
// The key must be comparable and reflexive. For composite dimensions use
// a struct. Memory grows with the number of groups, not the row count.
func GroupBy[T any, K comparable, A any](ctx context.Context, source Stream[T], key func(T) K, add func(*A, T) error) ([]Group[K, A], error) {
	return Plan[T, K, A]{Key: key, Add: add}.Run(ctx, source)
}

// ErrGroupLimit indicates that a new key would exceed MaxGroups.
var ErrGroupLimit = errors.New("olap: group limit exceeded")

// Plan is a reusable typed aggregation. Key and Add are required. Where
// filters input rows. Having filters completed groups. Compare orders the
// result using the slices.SortStableFunc convention. Zero limits are unbounded.
type Plan[T any, K comparable, A any] struct {
	// BlockSpill batches overflow rows by key. Add must be independent
	// across keys and input rows must round-trip through JSON.
	BlockSpill bool
	Budget     Budget
	Where      func(T) bool
	Key        func(T) K
	Add        func(*A, T) error
	Having     func(Group[K, A]) bool
	Compare    func(Group[K, A], Group[K, A]) int
	MaxGroups  int
	Limit      int
	// Workers above one split the groups between that many goroutines, with
	// the same results. Add, Having and Compare must then be safe to call
	// concurrently for different keys. A budget with a spill directory
	// always runs on one goroutine.
	Workers int
}

// Run consumes sources in order into a single set of groups. It returns no
// partial results on error. Each invocation owns its aggregation state.
func (p Plan[T, K, A]) Run(ctx context.Context, sources ...Stream[T]) ([]Group[K, A], error) {
	return p.execute(ctx, &execution{budget: p.Budget}, sources)
}

func (p Plan[T, K, A]) execute(ctx context.Context, q *execution, sources []Stream[T]) ([]Group[K, A], error) {
	if p.Key == nil || p.Add == nil || p.MaxGroups < 0 || p.Limit < 0 || p.Workers < 0 {
		return nil, errors.New("olap: expected key, accumulator and nonnegative limits")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.Budget.validate(); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, executionKey{}, q)
	op := q.start("aggregate", p.Budget)
	defer op.finish()
	var result []Group[K, A]
	var err error
	if p.Workers > 1 && !p.Budget.spills() {
		result, err = p.runParallel(ctx, op, sources)
	} else if p.Budget.MemoryBytes > 0 || q.measure {
		result, err = p.runBounded(ctx, op, sources)
	} else {
		result, err = p.runMemory(ctx, op, sources)
	}
	op.stats.OutputRows = int64(len(result))
	return result, err
}

func (p Plan[T, K, A]) runMemory(ctx context.Context, op *operator, sources []Stream[T]) ([]Group[K, A], error) {
	positions := make(map[K]int)
	var groups slab[Group[K, A]]
	visit := func(row T) error {
		op.stats.InputRows++
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.Where != nil && !p.Where(row) {
			return nil
		}
		k := p.Key(row)
		index, ok := positions[k]
		if !ok {
			if p.MaxGroups > 0 && groups.n >= p.MaxGroups {
				return ErrGroupLimit
			}
			index = groups.push(Group[K, A]{Key: k})
			positions[k] = index
		}
		return p.Add(&groups.at(index).Value, row)
	}
	if err := consume(ctx, sources, visit); err != nil {
		return nil, err
	}
	positions = nil // the index is no longer needed while ranking
	return p.finish(ctx, groups.n, groups.at)
}

func consume[T any](ctx context.Context, sources []Stream[T], visit func(T) error) error {
	for _, source := range sources {
		if source == nil {
			return errors.New("olap: nil source")
		}
		if err := source(ctx, visit); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// finish filters, orders and limits n groups in first-seen order.
func (p Plan[T, K, A]) finish(ctx context.Context, n int, group func(int) *Group[K, A]) ([]Group[K, A], error) {
	var keep func(*Group[K, A]) bool
	if p.Having != nil {
		keep = func(g *Group[K, A]) bool { return p.Having(*g) }
	}
	var compare func(a, b *Group[K, A]) int
	if p.Compare != nil {
		compare = func(a, b *Group[K, A]) int { return p.Compare(*a, *b) }
	}
	return selectTop(ctx, n, group, keep, compare, p.Limit)
}

// selectTop returns the first limit entries in stable order. Nil callbacks
// keep every entry and the original order.
func selectTop[E any](ctx context.Context, n int, entry func(int) *E, keep func(*E) bool, compare func(a, b *E) int, limit int) ([]E, error) {
	// Keep the earliest ties and avoid copying and sorting the entire input.
	top := compare != nil && limit > 0 && limit < n/2 && limit <= 128
	size := n
	if top {
		size = limit
	}
	result := make([]E, 0, size)
	for i := range n {
		if i%1024 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		candidate := entry(i)
		if keep != nil && !keep(candidate) {
			continue
		}
		if !top {
			result = append(result, *candidate)
			continue
		}
		if len(result) == limit {
			if compare(candidate, &result[len(result)-1]) >= 0 {
				continue
			}
			result = result[:len(result)-1]
		}
		at := sort.Search(len(result), func(i int) bool { return compare(candidate, &result[i]) < 0 })
		result = slices.Insert(result, at, *candidate)
	}
	if compare != nil && !top {
		slices.SortStableFunc(result, func(a, b E) int { return compare(&a, &b) })
	}
	if limit > 0 && len(result) > limit {
		result = slices.Delete(result, limit, len(result))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
