// Package olap provides typed streaming reductions over Drops queries and
// other sources. Keep projection and filtering in the source when possible.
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
}

// Run consumes sources in order into a single set of groups. It returns no
// partial results on error. Each invocation owns its aggregation state.
func (p Plan[T, K, A]) Run(ctx context.Context, sources ...Stream[T]) ([]Group[K, A], error) {
	return p.execute(ctx, &execution{budget: p.Budget}, sources)
}

func (p Plan[T, K, A]) execute(ctx context.Context, q *execution, sources []Stream[T]) ([]Group[K, A], error) {
	if p.Key == nil || p.Add == nil || p.MaxGroups < 0 || p.Limit < 0 {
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
	if p.Budget.MemoryBytes > 0 || q.measure {
		result, err = p.runBounded(ctx, op, sources)
	} else {
		result, err = p.runMemory(ctx, op, sources)
	}
	op.stats.OutputRows = int64(len(result))
	return result, err
}

func (p Plan[T, K, A]) runMemory(ctx context.Context, op *operator, sources []Stream[T]) ([]Group[K, A], error) {
	positions := make(map[K]int)
	var groups []Group[K, A]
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
			if p.MaxGroups > 0 && len(groups) >= p.MaxGroups {
				return ErrGroupLimit
			}
			index = len(groups)
			positions[k] = index
			groups = append(groups, Group[K, A]{Key: k})
		}
		return p.Add(&groups[index].Value, row)
	}
	if err := consume(ctx, sources, visit); err != nil {
		return nil, err
	}
	return p.finish(ctx, groups)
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

func (p Plan[T, K, A]) finish(ctx context.Context, groups []Group[K, A]) ([]Group[K, A], error) {
	if p.Having != nil {
		groups = slices.DeleteFunc(groups, func(g Group[K, A]) bool { return !p.Having(g) })
	}
	if p.Compare != nil && p.Limit > 0 && p.Limit < len(groups)/2 && p.Limit <= 128 {
		// Keep the earliest ties and avoid sorting the entire input.
		best := slices.Clone(groups[:p.Limit])
		slices.SortStableFunc(best, p.Compare)
		for i, candidate := range groups[p.Limit:] {
			if i%1024 == 0 && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if p.Compare(candidate, best[len(best)-1]) >= 0 {
				continue
			}
			at := sort.Search(len(best), func(i int) bool { return p.Compare(candidate, best[i]) < 0 })
			copy(best[at+1:], best[at:])
			best[at] = candidate
		}
		groups = best
	} else if p.Compare != nil {
		slices.SortStableFunc(groups, p.Compare)
	}
	if p.Limit > 0 && len(groups) > p.Limit {
		groups = slices.Delete(groups, p.Limit, len(groups))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return groups, nil
}
