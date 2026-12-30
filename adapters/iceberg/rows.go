package iceberg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/bernardoforcillo/drops"
)

type rows struct {
	ctx   context.Context
	names []string
	next  func() (arrow.RecordBatch, error, bool)
	stop  func()
	batch arrow.RecordBatch
	index int
	err   error
}

var _ drops.Rows = (*rows)(nil)

func (r *rows) Columns() ([]string, error) { return slices.Clone(r.names), nil }
func (r *rows) Err() error                 { return r.err }

func (r *rows) Close() error {
	if r.batch != nil {
		r.batch.Release()
		r.batch = nil
	}
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
	return nil
}

func (r *rows) Next() bool {
	if r.stop == nil {
		return false
	}
	for {
		if r.err = r.ctx.Err(); r.err != nil {
			r.Close()
			return false
		}
		if r.batch != nil {
			r.index++
			if int64(r.index) < r.batch.NumRows() {
				return true
			}
			r.batch.Release()
			r.batch = nil
		}
		batch, err, ok := r.next()
		r.batch = batch
		if !ok || err != nil {
			r.err = err
			r.Close()
			return false
		}
		r.index = -1
	}
}

func (r *rows) Scan(dest ...any) error {
	if r.batch == nil {
		return errors.New("iceberg: Scan requires a current row")
	}
	if len(dest) != len(r.names) {
		return fmt.Errorf("iceberg: expected %d destinations, got %d", len(r.names), len(dest))
	}
	for i, target := range dest {
		value, err := cell(r.batch.Column(i), r.index)
		if err == nil {
			err = assign(target, value)
		}
		if err != nil {
			return fmt.Errorf("iceberg: column %q: %w", r.names[i], err)
		}
	}
	return nil
}

// Values must remain valid after the Arrow buffer is released.
func cell(col arrow.Array, i int) (any, error) {
	if col.IsNull(i) {
		return nil, nil
	}
	switch a := col.(type) {
	case *array.Boolean:
		return a.Value(i), nil
	case *array.Int32:
		return a.Value(i), nil
	case *array.Int64:
		return a.Value(i), nil
	case *array.Float32:
		return a.Value(i), nil
	case *array.Float64:
		return a.Value(i), nil
	case *array.String:
		return strings.Clone(a.Value(i)), nil
	case *array.LargeString:
		return strings.Clone(a.Value(i)), nil
	case *array.Binary:
		return slices.Clone(a.Value(i)), nil
	case *array.LargeBinary:
		return slices.Clone(a.Value(i)), nil
	case *array.FixedSizeBinary:
		return slices.Clone(a.Value(i)), nil
	case *array.Date32:
		return a.Value(i).ToTime(), nil
	case *array.Timestamp:
		return a.Value(i).ToTime(a.DataType().(*arrow.TimestampType).Unit), nil
	case *array.Time64:
		return a.ValueStr(i), nil
	case *array.Decimal128:
		return a.ValueStr(i), nil
	default:
		return nil, fmt.Errorf("unsupported Arrow type %s", col.DataType())
	}
}

func assign(target, value any) error {
	ptr := reflect.ValueOf(target)
	if ptr.Kind() != reflect.Pointer || ptr.IsNil() {
		return errors.New("expected a non-nil destination pointer")
	}
	if scanner, ok := target.(sql.Scanner); ok {
		return scanner.Scan(value)
	}
	dst := ptr.Elem()
	if value == nil {
		switch dst.Kind() {
		case reflect.Pointer, reflect.Interface, reflect.Slice:
			dst.SetZero()
			return nil
		}
		return fmt.Errorf("cannot scan NULL into %T", target)
	}
	if dst.Kind() == reflect.Pointer {
		elem := reflect.New(dst.Type().Elem())
		if err := assign(elem.Interface(), value); err != nil {
			return err
		}
		dst.Set(elem)
		return nil
	}
	src := reflect.ValueOf(value)
	if src.Type().AssignableTo(dst.Type()) {
		dst.Set(src)
		return nil
	}
	switch dst.Kind() {
	case reflect.Int, reflect.Int32, reflect.Int64:
		if (src.Kind() == reflect.Int32 || src.Kind() == reflect.Int64) && !dst.OverflowInt(src.Int()) {
			dst.SetInt(src.Int())
			return nil
		}
	case reflect.Float64:
		if src.Kind() == reflect.Float32 {
			dst.SetFloat(src.Float())
			return nil
		}
	}
	return fmt.Errorf("cannot scan %T into %T", value, target)
}
