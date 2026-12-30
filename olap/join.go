package olap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
)

// Join builds an equality index on the right input and streams the left.
// A false key match represents SQL NULL. Project gets nil for unmatched
// rows in a left join. Matches keep left order and then right order.
type Join[L, R any, K comparable, O any] struct {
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
		defer func() {
			if disk != nil {
				err = errors.Join(err, disk.close())
			}
		}()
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
					if err := appendMatch(disk, match[K, R]{k, r}); err != nil {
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
					return appendMatch(disk, entry)
				}
			}
			index[key] = append(index[key], row)
			return nil
		})
		if err != nil {
			return err
		}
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
				if err := readMatches(disk, key, emit); err != nil {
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

func appendMatch[K comparable, R any](disk *workspace, entry match[K, R]) error {
	path, err := keyPath(disk, entry.Key)
	if err != nil {
		return err
	}
	data, err := encode(entry)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := disk.reserve(int64(len(data))); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := file.Write(data)
	disk.op.stats.BytesWritten += int64(n)
	return errors.Join(err, file.Close())
}

func readMatches[K comparable, R any](disk *workspace, key K, emit func(R) error) error {
	path, err := keyPath(disk, key)
	if err != nil {
		return err
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	defer func() { disk.op.stats.BytesRead += decoder.InputOffset() }()
	for {
		var item match[K, R]
		err := decoder.Decode(&item)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if item.Key != key {
			return ErrSpillValue
		}
		if err := emit(item.Row); err != nil {
			return err
		}
	}
}
