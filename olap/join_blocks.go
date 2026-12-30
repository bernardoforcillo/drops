package olap

import (
	"context"
	"errors"
)

func appendMatchBlock[K comparable, T any](set *blockSet, disk *workspace, side string, entry match[K, T]) error {
	id, err := blockID(entry.Key)
	if err != nil {
		return err
	}
	log, err := set.open(disk, id, side)
	if err != nil {
		return err
	}
	data, err := blockValue(entry)
	if err != nil {
		return err
	}
	size := encodedCharge[match[K, T]](len(data))
	if size > disk.op.budget.MemoryBytes || (disk.op.query.budget.MemoryBytes > 0 && size > disk.op.query.budget.MemoryBytes) {
		return ErrMemoryBudget
	}
	return log.append(data)
}

func (j Join[L, R, K, O]) probeBlocks(ctx context.Context, disk *workspace, right *blockSet, left Stream[L], visit func(O) error) (err error) {
	op := disk.op
	var probes blockSet
	defer func() { err = errors.Join(err, probes.close()) }()
	emit := func(l L, r *R) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		op.stats.OutputRows++
		return visit(j.Project(l, r))
	}
	err = left(ctx, func(row L) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		op.stats.InputRows++
		key, valid := j.LeftKey(row)
		if !valid {
			if j.LeftOuter {
				return emit(row, nil)
			}
			return nil
		}
		return appendMatchBlock(&probes, disk, "left", match[K, L]{key, row})
	})
	if err != nil {
		return err
	}
	for id, log := range probes {
		if log == nil {
			continue
		}
		if err := j.probePartition(ctx, log, right[id], emit); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Index bounded chunks of probes. A hot build key streams past the
// probes without retaining its entire duplicate chain in memory.
func (j Join[L, R, K, O]) probePartition(ctx context.Context, left, right *blockLog, emit func(L, *R) error) error {
	op := left.disk.op
	type probe struct {
		row     L
		matched bool
	}
	index := make(map[K][]probe)
	var held int64
	flush := func() error {
		if len(index) == 0 {
			return nil
		}
		if right != nil {
			err := scanBlocks(ctx, right, 0, func(m match[K, R], _ int) error {
				rows := index[m.Key]
				for i := range rows {
					rows[i].matched = true
					value := m.Row
					if err := emit(rows[i].row, &value); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if j.LeftOuter {
			for _, rows := range index {
				for _, row := range rows {
					if !row.matched {
						if err := emit(row.row, nil); err != nil {
							return err
						}
					}
				}
			}
		}
		index = make(map[K][]probe)
		err := op.retain(-held)
		held = 0
		return err
	}
	err := scanBlocks(ctx, left, 0, func(m match[K, L], length int) error {
		size := encodedCharge[match[K, L]](length)
		if err := op.retain(size); err != nil {
			if !errors.Is(err, ErrMemoryBudget) || held == 0 {
				return err
			}
			if err := flush(); err != nil {
				return err
			}
			if err := op.retain(size); err != nil {
				return err
			}
		}
		held += size
		index[m.Key] = append(index[m.Key], probe{row: m.Row})
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}
