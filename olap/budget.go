package olap

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
)

// Budget applies to a plan and its joins. Zero MemoryBytes selects the unbounded
// in-memory path. A nonempty SpillDir enables temporary storage when the
// operator would exceed the limit. DiskBytes bounds temporary file contents.
type Budget struct {
	MemoryBytes int64
	SpillDir    string
	DiskBytes   int64
}

var (
	ErrMemoryBudget = errors.New("olap: memory budget exceeded")
	ErrDiskBudget   = errors.New("olap: disk budget exceeded")
	ErrSpillValue   = errors.New("olap: value cannot be spilled losslessly")
)

func (b Budget) validate() error {
	if b.MemoryBytes < 0 || b.DiskBytes < 0 {
		return errors.New("olap: negative budget")
	}
	return nil
}

// charge accounts for retained payloads, inline values and index entries.
// It is a logical working-set estimate rather than a process RSS limit.
func charge[T any](value T) (int64, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return 0, fmt.Errorf("olap: size value: %w", err)
	}
	return encodedCharge[T](len(data)), nil
}

func encodedCharge[T any](length int) int64 {
	return 32 + int64(reflect.TypeFor[T]().Size()) + int64(length)
}

func measure[T any](op *operator, value T) (int64, error) {
	n, err := charge(value)
	if err != nil && op.budget.MemoryBytes == 0 && op.query.budget.MemoryBytes == 0 {
		// Unbounded analysis must also accept values without a JSON encoding.
		return 32 + int64(reflect.TypeFor[T]().Size()), nil
	}
	return n, err
}

// Spilling is opt-in. Reject lossy encodings (including omitted fields)
// before an accumulator or a join input is discarded.
func encode[T any](value T) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSpillValue, err)
	}
	var decoded T
	if err := json.Unmarshal(data, &decoded); err != nil || !reflect.DeepEqual(decoded, value) {
		return nil, ErrSpillValue
	}
	return data, nil
}

type workspace struct {
	dir          string
	bytes, limit int64
	op           *operator
	files        [partitionCount]*partition
}

func (op *operator) workspace() (*workspace, error) {
	b := op.budget
	if b.SpillDir == "" {
		return nil, ErrMemoryBudget
	}
	dir, err := os.MkdirTemp(b.SpillDir, "drops-olap-")
	if err != nil {
		return nil, err
	}
	op.stats.Spilled = true
	return &workspace{dir: dir, limit: b.DiskBytes, op: op}, nil
}

func (w *workspace) close() error {
	w.op.query.disk -= w.bytes
	var err error
	for _, p := range w.files {
		if p != nil {
			err = errors.Join(err, p.file.Close())
		}
	}
	return errors.Join(err, os.RemoveAll(w.dir))
}

func (w *workspace) reserve(delta int64) error {
	q := w.op.query
	if q.budget.DiskBytes > 0 && delta > q.budget.DiskBytes-q.disk {
		return ErrDiskBudget
	}
	if w.limit > 0 && delta > w.limit-w.bytes {
		return ErrDiskBudget
	}
	w.bytes += delta
	q.disk += delta
	q.report.PeakDiskBytes = max(q.report.PeakDiskBytes, q.disk)
	return nil
}
