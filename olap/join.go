package olap

import (
	"context"
	"encoding/json"
	"errors"
)

// Join builds an equality index on the right input and streams the left.
// A false key match represents SQL NULL. Project gets nil for unmatched
// rows in a left join. Matches keep left order and then right order.
// The right row passed to Project is shared between matches: Project may
// retain it but must not modify it.
type Join[L, R any, K comparable, O any] struct {
	// Unordered permits block joins to emit matches in partition order.
	Unordered bool
	LeftKey   func(L) (K, bool)
	RightKey  func(R) (K, bool)
	Project   func(L, *R) O
	LeftOuter bool
	Budget    Budget
	// Workers above one build and probe on that many goroutines, with the
	// same output order. LeftKey and Project must then be safe to call
	// concurrently. The sources and the visitor stay on the calling
	// goroutine. A budget with a spill directory runs on one goroutine.
	Workers int
}

type match[K comparable, R any] struct {
	Key K
	Row R
}

// Rows of one key form a ring in input order. The index points at the last
// row, whose next is the first, so duplicates need no slice of their own.
type indexed[R any] struct {
	row  R
	next int
}

type joinIndex[K comparable, R any] struct {
	last map[K]int
	rows slab[indexed[R]]
}

func newJoinIndex[K comparable, R any]() *joinIndex[K, R] {
	return &joinIndex[K, R]{last: make(map[K]int)}
}

func (x *joinIndex[K, R]) add(key K, row R) {
	at := x.rows.push(indexed[R]{row: row, next: x.rows.n})
	if last, ok := x.last[key]; ok {
		tail := x.rows.at(last)
		x.rows.at(at).next, tail.next = tail.next, at
	}
	x.last[key] = at
}

// Stream returns a reusable join source. Each execution owns its index.
func (j Join[L, R, K, O]) Stream(left Stream[L], right Stream[R]) Stream[O] {
	return func(ctx context.Context, visit func(O) error) (err error) {
		if left == nil || right == nil || j.LeftKey == nil || j.RightKey == nil || j.Project == nil {
			return errors.New("olap: incomplete join")
		}
		if j.Workers < 0 {
			return errors.New("olap: negative workers")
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
		if j.Workers > 1 && !budget.spills() && !q.budget.spills() {
			return j.streamParallel(ctx, op, left, right, visit)
		}
		index := newJoinIndex[K, R]()
		var sizes *sizer[match[K, R]]
		if budget.MemoryBytes > 0 || q.measure {
			sizes = newSizer[match[K, R]](op)
		}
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
			for k, last := range index.last {
				for at := index.rows.at(last).next; ; at = index.rows.at(at).next {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := storeMatch(disk, &blocks, batched, match[K, R]{k, index.rows.at(at).row}); err != nil {
						return err
					}
					if at == last {
						break
					}
				}
			}
			index = newJoinIndex[K, R]()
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
			if sizes != nil {
				size, err := sizes.measure(entry)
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
			index.add(key, row)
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
			if valid && disk != nil {
				found, err := j.probeDisk(ctx, disk, key, row, visit)
				if found || err != nil {
					return err
				}
			} else if last, ok := index.last[key]; valid && ok {
				// A visitor can evict the index. Finish this key from memory.
				live := &index.rows
				for at := live.at(last).next; ; {
					if err := ctx.Err(); err != nil {
						return err
					}
					match := live.at(at)
					op.stats.OutputRows++
					if err := visit(j.Project(row, &match.row)); err != nil {
						return err
					}
					if at == last {
						return nil
					}
					at = match.next
				}
			}
			if j.LeftOuter {
				op.stats.OutputRows++
				return visit(j.Project(row, nil))
			}
			return nil
		})
	}
}

// probeDisk is separate so the in-memory probe needs no closure per row.
func (j Join[L, R, K, O]) probeDisk(ctx context.Context, disk *workspace, key K, row L, visit func(O) error) (found bool, err error) {
	err = readMatches(ctx, disk, key, func(r R) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		found = true
		disk.op.stats.OutputRows++
		return visit(j.Project(row, &r))
	})
	return found, err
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
