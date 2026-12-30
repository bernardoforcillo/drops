package olap

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
)

type ranked[K comparable, A any] struct {
	Group   Group[K, A]
	Ordinal int
}

// retained caches the charge of a live entry, so an update only sizes the new
// state.
type retained[K comparable, A any] struct {
	entry ranked[K, A]
	size  int64
}

func (p Plan[T, K, A]) runBounded(ctx context.Context, op *operator, sources []Stream[T]) (result []Group[K, A], err error) {
	positions := make(map[K]int)
	var groups slab[retained[K, A]]
	sizes := newSizer[ranked[K, A]](op)
	var disk *workspace
	var blocks blockSet
	count := 0
	defer func() {
		if disk != nil {
			if cleanupErr := errors.Join(blocks.close(), disk.close()); cleanupErr != nil {
				result = nil
				err = errors.Join(err, cleanupErr)
			}
		}
	}()
	visit := func(row T) error {
		op.stats.InputRows++
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.Where != nil && !p.Where(row) {
			return nil
		}
		key := p.Key(row)
		if disk != nil && p.BlockSpill {
			saved := row // keep row off the heap on the in-memory path
			return appendGroup(&blocks, disk, groupBlock[T, K, A]{Key: key, Ordinal: int(op.stats.InputRows), Row: &saved})
		}
		var live *retained[K, A]
		var location chain
		var exists bool
		if disk == nil {
			var index int
			if index, exists = positions[key]; exists {
				live = groups.at(index)
			}
		} else {
			live = new(retained[K, A])
			var err error
			location, err = lookup(disk, key, true)
			if err != nil {
				return err
			}
			exists = location.at != 0
			if exists {
				data, _, err := location.part.value(location.first)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(data, &live.entry); err != nil {
					return err
				}
				if live.entry.Group.Key != key {
					return ErrSpillValue
				}
			}
		}
		if !exists {
			if p.MaxGroups > 0 && count >= p.MaxGroups {
				return ErrGroupLimit
			}
			entry := ranked[K, A]{Group: Group[K, A]{Key: key}, Ordinal: count}
			count++
			if disk == nil {
				index := groups.push(retained[K, A]{entry: entry})
				positions[key] = index
				live = groups.at(index)
			} else {
				live.entry = entry
			}
		}
		if err := p.Add(&live.entry.Group.Value, row); err != nil {
			return err
		}
		size, err := sizes.measure(live.entry)
		if err != nil {
			return err
		}
		if p.Budget.MemoryBytes > 0 && size > p.Budget.MemoryBytes {
			return ErrMemoryBudget
		}
		if disk != nil {
			return saveGroup(location, live.entry)
		}
		err = op.retain(size - live.size)
		if err == nil {
			live.size = size
			return nil
		}
		if !errors.Is(err, ErrMemoryBudget) {
			return err
		}
		disk, err = op.workspace()
		if err != nil {
			return err
		}
		for i := range groups.n {
			item := &groups.at(i).entry
			if err := ctx.Err(); err != nil {
				return err
			}
			if p.BlockSpill {
				if err := appendGroup(&blocks, disk, groupBlock[T, K, A]{Key: item.Group.Key, Ordinal: item.Ordinal, State: &item.Group.Value}); err != nil {
					return err
				}
				continue
			}
			location, err := lookup(disk, item.Group.Key, true)
			if err != nil {
				return err
			}
			if err := saveGroup(location, *item); err != nil {
				return err
			}
		}
		positions, groups = nil, slab[retained[K, A]]{}
		return op.retain(-op.held)
	}
	if err := consume(ctx, sources, visit); err != nil {
		return nil, err
	}
	if disk != nil {
		if p.BlockSpill {
			return p.replay(ctx, op, &blocks)
		}
		return p.readSpill(ctx, disk)
	}
	positions = nil // the index is no longer needed while ranking
	return p.finish(ctx, groups.n, func(i int) *Group[K, A] { return &groups.at(i).entry.Group })
}

func saveGroup[K comparable, A any](location chain, entry ranked[K, A]) error {
	data, err := encode(entry)
	if err != nil {
		return err
	}
	return location.put(data, false)
}

// Keep only the best Limit groups, breaking ties by first encounter.
// With no limit the complete returned slice must fit the budget.
func (p Plan[T, K, A]) readSpill(ctx context.Context, disk *workspace) ([]Group[K, A], error) {
	return p.rank(disk.op, func(visit func(ranked[K, A]) error) error {
		return disk.walk(ctx, func(data []byte) error {
			var entry ranked[K, A]
			if err := json.Unmarshal(data, &entry); err != nil {
				return err
			}
			return visit(entry)
		})
	})
}

func (p Plan[T, K, A]) rank(op *operator, read func(func(ranked[K, A]) error) error) ([]Group[K, A], error) {
	var best []ranked[K, A]
	sizes := newSizer[ranked[K, A]](op)
	compare := func(a, b ranked[K, A]) int {
		if p.Compare != nil {
			if order := p.Compare(a.Group, b.Group); order != 0 {
				return order
			}
		}
		return a.Ordinal - b.Ordinal
	}
	err := read(func(entry ranked[K, A]) error {
		if p.Having != nil && !p.Having(entry.Group) {
			return nil
		}
		index, _ := slices.BinarySearchFunc(best, entry, compare)
		if p.Limit > 0 && len(best) == p.Limit {
			if index == len(best) {
				return nil
			}
			old, err := sizes.charge(best[len(best)-1])
			if err != nil {
				return err
			}
			if err := op.retain(-old); err != nil {
				return err
			}
			best = best[:len(best)-1]
		}
		size, err := sizes.charge(entry)
		if err != nil {
			return err
		}
		if err := op.retain(size); err != nil {
			return err
		}
		best = slices.Insert(best, index, entry)
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]Group[K, A], len(best))
	for i, entry := range best {
		result[i] = entry.Group
	}
	return result, nil
}
