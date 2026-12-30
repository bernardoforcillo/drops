package olap

import (
	"context"
	"errors"
)

// A snapshot represents rows already reduced before the first overflow.
// Subsequent rows are replayed once, in encounter order within each key.
type groupBlock[T any, K comparable, A any] struct {
	Key     K
	Ordinal int
	State   *A `json:",omitempty"`
	Row     *T `json:",omitempty"`
}

func appendGroup[T any, K comparable, A any](blocks *blockSet, disk *workspace, entry groupBlock[T, K, A]) error {
	id, err := blockID(entry.Key)
	if err != nil {
		return err
	}
	log, err := blocks.open(disk, id, "group")
	if err != nil {
		return err
	}
	return writeBlock(log, entry)
}

func (p Plan[T, K, A]) replay(ctx context.Context, op *operator, blocks *blockSet) ([]Group[K, A], error) {
	count := 0
	sizes := newSizer[ranked[K, A]](op)
	return p.rank(op, func(visit func(ranked[K, A]) error) error {
		for _, log := range blocks {
			if log == nil {
				continue
			}
			for start := int64(0); start < log.size; {
				end := log.size
				groups := make(map[K]retained[K, A])
				var held int64
				full := false
				err := scanBlocks(ctx, log, start, func(row groupBlock[T, K, A], _ int) error {
					live, exists := groups[row.Key]
					entry, previous := live.entry, live.size
					if full && !exists {
						return writeBlock(log, row)
					}
					if !exists {
						entry = ranked[K, A]{Group: Group[K, A]{Key: row.Key}, Ordinal: row.Ordinal}
					}
					if row.State != nil {
						entry.Group.Value = *row.State
					} else if err := p.Add(&entry.Group.Value, *row.Row); err != nil {
						return err
					}
					size, err := sizes.charge(entry)
					if err != nil {
						return err
					}
					if size > op.budget.MemoryBytes {
						return ErrMemoryBudget
					}
					if err := op.retain(size - previous); err != nil {
						if !errors.Is(err, ErrMemoryBudget) {
							return err
						}
						// Defer this key and all subsequent unseen keys. Save the updated
						// state so a callback is never replayed for an already reduced row.
						full = true
						delete(groups, row.Key)
						if err := op.retain(-previous); err != nil {
							return err
						}
						held -= previous
						return writeBlock(log, groupBlock[T, K, A]{Key: row.Key, Ordinal: entry.Ordinal, State: &entry.Group.Value})
					}
					held += size - previous
					groups[row.Key] = retained[K, A]{entry: entry, size: size}
					return nil
				})
				if err != nil {
					return err
				}
				if len(groups) == 0 {
					return ErrMemoryBudget
				}
				count += len(groups)
				if p.MaxGroups > 0 && count > p.MaxGroups {
					return ErrGroupLimit
				}
				if err := op.retain(-held); err != nil {
					return err
				}
				for _, entry := range groups {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := visit(entry.entry); err != nil {
						return err
					}
				}
				start = end
			}
		}
		return nil
	})
}
