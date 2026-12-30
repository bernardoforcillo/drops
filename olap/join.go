package olap

import (
	"context"
	"encoding/json"
	"errors"
)

// Join builds an equality index on the right input and streams the left.
// A false key match represents SQL NULL. Project gets nil for unmatched
// rows in a left join. Matches keep left order and then right order.
type Join[L, R any, K comparable, O any] struct {
	// Unordered permits block joins to emit matches in partition order.
	Unordered bool
	LeftKey   func(L) (K, bool)
	RightKey  func(R) (K, bool)
	Project   func(L, *R) O
	LeftOuter bool
	Budget    Budget
}

type match[K comparable, R any] struct {
	Key K
	Row R
}

// Stream returns a reusable join source. Each execution owns its index.
func (j Join[L, R, K, O]) Stream(left Stream[L], right Stream[R]) Stream[O] {
	return func(ctx context.Context, visit func(O) error) (err error) {
		if left == nil || right == nil || j.LeftKey == nil || j.RightKey == nil || j.Project == nil {
			return errors.New("olap: incomplete join")
		}
		if err := j.Budget.validate(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		q, _ := ctx.Value(executionKey{}).(*execution)
		if q == nil {
			q = &execution{budget: j.Budget}
		}
		budget := j.Budget
		if budget.MemoryBytes == 0 && q.budget.MemoryBytes > 0 {
			budget = q.budget
		}
		op := q.start("hash_join", budget)
		defer op.finish()
		index := make(map[K][]R)
		var disk *workspace
		var blocks blockSet
		defer func() {
			if disk != nil {
				err = errors.Join(err, blocks.close(), disk.close())
			}
		}()
		batched := j.Unordered
		spill := func() error {
			var err error
			disk, err = op.workspace()
			if err != nil {
				return err
			}
			for k, rows := range index {
				for _, r := range rows {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := storeMatch(disk, &blocks, batched, match[K, R]{k, r}); err != nil {
						return err
					}
				}
			}
			index = nil
			op.spill = nil
			return op.retain(-op.held)
		}
		err = right(ctx, func(row R) error {
			op.stats.InputRows++
			if err := ctx.Err(); err != nil {
				return err
			}
			key, valid := j.RightKey(row)
			if !valid {
				return nil
			}
			entry := match[K, R]{key, row}
			if disk != nil && batched {
				return appendMatchBlock(&blocks, disk, "right", entry)
			}
			if budget.MemoryBytes > 0 || q.measure {
				size, err := measure(op, entry)
				if err != nil {
					return err
				}
				if (budget.MemoryBytes > 0 && size > budget.MemoryBytes) || (q.budget.MemoryBytes > 0 && size > q.budget.MemoryBytes) {
					return ErrMemoryBudget
				}
				if disk == nil {
					if err := op.retain(size); err != nil {
						if !errors.Is(err, ErrMemoryBudget) {
							return err
						}
						if err := spill(); err != nil {
							return err
						}
					}
				}
				if disk != nil {
					return storeMatch(disk, &blocks, batched, entry)
				}
			}
			index[key] = append(index[key], row)
			return nil
		})
		if err != nil {
			return err
		}
		if batched && disk != nil {
			return j.probeBlocks(ctx, disk, &blocks, left, visit)
		}
		// If a downstream operator evicts an index mid-probe, retain
		// the original probe order and resume with indexed lookups.
		batched = false
		if disk == nil && op.held > 0 && budget.SpillDir != "" {
			op.spill = spill
		}
		return left(ctx, func(row L) error {
			op.stats.InputRows++
			if err := ctx.Err(); err != nil {
				return err
			}
			key, valid := j.LeftKey(row)
			found := false
			emit := func(r R) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				found = true
				op.stats.OutputRows++
				return visit(j.Project(row, &r))
			}
			if valid && disk != nil {
				if err := readMatches(ctx, disk, key, emit); err != nil {
					return err
				}
			} else if valid {
				for _, r := range index[key] {
					if err := emit(r); err != nil {
						return err
					}
				}
			}
			if !found && j.LeftOuter {
				op.stats.OutputRows++
				return visit(j.Project(row, nil))
			}
			return nil
		})
	}
}

func storeMatch[K comparable, R any](disk *workspace, blocks *blockSet, batched bool, entry match[K, R]) error {
	if batched {
		return appendMatchBlock(blocks, disk, "right", entry)
	}
	c, err := lookup(disk, entry.Key, true)
	if err != nil {
		return err
	}
	data, err := encode(entry)
	if err != nil {
		return err
	}
	return c.put(data, true)
}

func readMatches[K comparable, R any](ctx context.Context, disk *workspace, key K, emit func(R) error) error {
	c, err := lookup(disk, key, false)
	if err != nil {
		return err
	}
	for at := c.first; at != 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, next, err := c.part.value(at)
		if err != nil {
			return err
		}
		var item match[K, R]
		if err := json.Unmarshal(data, &item); err != nil {
			return err
		}
		if item.Key != key {
			return ErrSpillValue
		}
		if err := emit(item.Row); err != nil {
			return err
		}
		at = next
	}
	return nil
}
