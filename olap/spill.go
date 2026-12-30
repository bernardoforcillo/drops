package olap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
)

type ranked[K comparable, A any] struct {
	Group   Group[K, A]
	Ordinal int
}

func (p Plan[T, K, A]) runBounded(ctx context.Context, op *operator, sources []Stream[T]) (result []Group[K, A], err error) {
	groups := make(map[K]ranked[K, A])
	var disk *workspace
	count := 0
	defer func() {
		if disk != nil {
			if cleanupErr := disk.close(); cleanupErr != nil {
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
		entry, exists := groups[key]
		var previous int64
		if disk != nil {
			var err error
			entry, previous, err = loadGroup[K, A](disk, key)
			if err != nil {
				return err
			}
			exists = previous > 0
		} else if exists {
			var err error
			previous, err = measure(op, entry)
			if err != nil {
				return err
			}
		}
		if !exists {
			if p.MaxGroups > 0 && count >= p.MaxGroups {
				return ErrGroupLimit
			}
			entry = ranked[K, A]{Group: Group[K, A]{Key: key}, Ordinal: count}
			count++
		}
		if err := p.Add(&entry.Group.Value, row); err != nil {
			return err
		}
		size, err := measure(op, entry)
		if err != nil {
			return err
		}
		if p.Budget.MemoryBytes > 0 && size > p.Budget.MemoryBytes {
			return ErrMemoryBudget
		}
		if disk != nil {
			return saveGroup(disk, entry, previous)
		}
		err = op.retain(size - previous)
		if err == nil {
			groups[key] = entry
			return nil
		}
		if !errors.Is(err, ErrMemoryBudget) {
			return err
		}
		disk, err = op.workspace()
		if err != nil {
			return err
		}
		groups[key] = entry
		for _, item := range groups {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := saveGroup(disk, item, 0); err != nil {
				return err
			}
		}
		groups = nil
		return op.retain(-op.held)
	}
	if err := consume(ctx, sources, visit); err != nil {
		return nil, err
	}
	if disk != nil {
		return p.readSpill(ctx, disk)
	}
	result = make([]Group[K, A], len(groups))
	for _, entry := range groups {
		result[entry.Ordinal] = entry.Group
	}
	return p.finish(ctx, result)
}

func loadGroup[K comparable, A any](disk *workspace, key K) (ranked[K, A], int64, error) {
	var entry ranked[K, A]
	path, err := keyPath(disk, key)
	if err != nil {
		return entry, 0, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return entry, 0, nil
	}
	if err != nil {
		return entry, 0, err
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return entry, 0, err
	}
	disk.op.stats.BytesRead += int64(len(data))
	if entry.Group.Key != key {
		return entry, 0, ErrSpillValue
	}
	return entry, int64(len(data)), nil
}

func saveGroup[K comparable, A any](disk *workspace, entry ranked[K, A], previous int64) error {
	path, err := keyPath(disk, entry.Group.Key)
	if err != nil {
		return err
	}
	data, err := encode(entry)
	if err != nil {
		return err
	}
	if err := disk.reserve(int64(len(data)) - previous); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	disk.op.stats.BytesWritten += int64(len(data))
	return nil
}

// Keep only the best Limit groups, breaking ties by first encounter.
// With no limit the complete returned slice must fit the budget.
func (p Plan[T, K, A]) readSpill(ctx context.Context, disk *workspace) ([]Group[K, A], error) {
	dir, err := os.Open(disk.dir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var best []ranked[K, A]
	compare := func(a, b ranked[K, A]) int {
		if p.Compare != nil {
			if order := p.Compare(a.Group, b.Group); order != 0 {
				return order
			}
		}
		return a.Ordinal - b.Ordinal
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, err := dir.Readdirnames(1)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(filepath.Join(disk.dir, names[0]))
		if err != nil {
			return nil, err
		}
		var entry ranked[K, A]
		disk.op.stats.BytesRead += int64(len(data))
		if err := json.Unmarshal(data, &entry); err != nil {
			return nil, err
		}
		if p.Having != nil && !p.Having(entry.Group) {
			continue
		}
		index, _ := slices.BinarySearchFunc(best, entry, compare)
		if p.Limit > 0 && len(best) == p.Limit {
			if index == len(best) {
				continue
			}
			old, err := charge(best[len(best)-1])
			if err != nil {
				return nil, err
			}
			if err := disk.op.retain(-old); err != nil {
				return nil, err
			}
			best = best[:len(best)-1]
		}
		size, err := charge(entry)
		if err != nil {
			return nil, err
		}
		if err := disk.op.retain(size); err != nil {
			return nil, err
		}
		best = slices.Insert(best, index, entry)
	}
	result := make([]Group[K, A], len(best))
	for i, entry := range best {
		result[i] = entry.Group
	}
	return result, nil
}
