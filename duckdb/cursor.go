package duckdb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/bernardoforcillo/drops"
)

// Keyset pagination. OFFSET pagination makes the database read and
// discard every row before the page, and returns duplicates or skips
// rows when the table changes between two requests. A keyset page
// starts after the last row of the previous one instead:
//
//	spec := duckdb.NewCursorSpec(duckdb.KeyDesc(CreatedAt), duckdb.KeyAsc(ID))
//	page, err := posts.Query(db).Where(...).Page(ctx, spec, after, 50)
//	// page.Items, and page.Next for the following request
//
// The spec's keys must identify a row — end it with the primary key —
// or rows that tie on every key can fall between two pages. Key values
// must not be NULL: a NULL has no place in the comparison that picks
// up after it, so EncodeCursor refuses one rather than producing a
// cursor that silently skips rows.

// ErrBadCursor is returned for a cursor that does not decode, or that
// does not match the spec it is used with.
var ErrBadCursor = errors.New("drops/duckdb: invalid cursor")

// OrderKey is one column of a cursor spec and its direction.
type OrderKey struct {
	Col  ColRef
	Desc bool
}

// KeyAsc and KeyDesc make an OrderKey.
func KeyAsc(c ColRef) OrderKey  { return OrderKey{Col: c} }
func KeyDesc(c ColRef) OrderKey { return OrderKey{Col: c, Desc: true} }

// CursorSpec is the ordering a cursor pages through.
type CursorSpec struct{ keys []OrderKey }

// NewCursorSpec returns a spec over keys, most significant first.
func NewCursorSpec(keys ...OrderKey) CursorSpec {
	if len(keys) == 0 {
		panic("drops/duckdb: NewCursorSpec needs at least one key")
	}
	return CursorSpec{keys: append([]OrderKey(nil), keys...)}
}

// Keys returns the spec's keys.
func (s CursorSpec) Keys() []OrderKey { return append([]OrderKey(nil), s.keys...) }

// Cursor is an opaque page marker: the key values of the last row a
// page returned, typed, as URL-safe base64. The empty Cursor is the
// start.
type Cursor string

type cursorVal struct {
	T string `json:"t"`
	V string `json:"v"`
}

// EncodeCursor builds the cursor that resumes after a row whose key
// values are values, one per key of spec.
func EncodeCursor(spec CursorSpec, values ...any) (Cursor, error) {
	if len(values) != len(spec.keys) {
		return "", fmt.Errorf("%w: %d values for %d keys", ErrBadCursor, len(values), len(spec.keys))
	}
	wire := make([]cursorVal, len(values))
	for i, v := range values {
		cv, err := encodeCursorValue(v)
		if err != nil {
			return "", fmt.Errorf("%w: key %q: %v", ErrBadCursor, spec.keys[i].Col.col().name, err)
		}
		wire[i] = cv
	}
	b, err := json.Marshal(wire)
	if err != nil {
		return "", err
	}
	return Cursor(base64.RawURLEncoding.EncodeToString(b)), nil
}

func encodeCursorValue(v any) (cursorVal, error) {
	if t, ok := v.(time.Time); ok {
		return cursorVal{"t", t.Format(time.RFC3339Nano)}, nil
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return cursorVal{}, errors.New("NULL key value")
	}
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return cursorVal{}, errors.New("NULL key value")
		}
		rv = rv.Elem()
		if t, ok := rv.Interface().(time.Time); ok {
			return cursorVal{"t", t.Format(time.RFC3339Nano)}, nil
		}
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return cursorVal{"i", strconv.FormatInt(rv.Int(), 10)}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return cursorVal{"u", strconv.FormatUint(rv.Uint(), 10)}, nil
	case reflect.Float32, reflect.Float64:
		return cursorVal{"f", strconv.FormatFloat(rv.Float(), 'g', -1, 64)}, nil
	case reflect.String:
		return cursorVal{"s", rv.String()}, nil
	case reflect.Bool:
		return cursorVal{"b", strconv.FormatBool(rv.Bool())}, nil
	}
	return cursorVal{}, fmt.Errorf("a %T cannot be a cursor key", v)
}

// Decode returns the key values the cursor holds.
func (c Cursor) Decode() ([]any, error) {
	b, err := base64.RawURLEncoding.DecodeString(string(c))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadCursor, err)
	}
	var wire []cursorVal
	if err := json.Unmarshal(b, &wire); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadCursor, err)
	}
	out := make([]any, len(wire))
	for i, cv := range wire {
		var v any
		switch cv.T {
		case "i":
			v, err = strconv.ParseInt(cv.V, 10, 64)
		case "u":
			v, err = strconv.ParseUint(cv.V, 10, 64)
		case "f":
			v, err = strconv.ParseFloat(cv.V, 64)
		case "s":
			v = cv.V
		case "b":
			v, err = strconv.ParseBool(cv.V)
		case "t":
			v, err = time.Parse(time.RFC3339Nano, cv.V)
		default:
			err = fmt.Errorf("unknown value tag %q", cv.T)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBadCursor, err)
		}
		out[i] = v
	}
	return out, nil
}

// OrderByCursor appends the spec's ORDER BY.
func (s *SelectBuilder) OrderByCursor(spec CursorSpec) *SelectBuilder {
	for _, k := range spec.keys {
		if k.Desc {
			s.orderBy = append(s.orderBy, k.Col.col().Desc())
		} else {
			s.orderBy = append(s.orderBy, k.Col.col().Asc())
		}
	}
	return s
}

// After restricts the query to rows that come after c in spec's
// order. The empty cursor restricts nothing. A cursor that does not
// decode, or has the wrong number of values, makes the query fail
// with ErrBadCursor when it runs.
func (s *SelectBuilder) After(spec CursorSpec, c Cursor) *SelectBuilder {
	if c == "" {
		return s
	}
	vals, err := c.Decode()
	if err == nil && len(vals) != len(spec.keys) {
		err = fmt.Errorf("%w: it holds %d values and the spec has %d keys", ErrBadCursor, len(vals), len(spec.keys))
	}
	if err != nil {
		s.err = err
		return s
	}
	return s.Where(keysetAfter(spec.keys, vals))
}

// keysetAfter renders the row-after predicate for keys of mixed
// direction: (k1 > v1) OR (k1 = v1 AND k2 > v2) OR ..., with > turned
// to < on a descending key.
func keysetAfter(keys []OrderKey, vals []any) drops.Expression {
	ors := make([]drops.Expression, len(keys))
	for i, k := range keys {
		ands := make([]drops.Expression, 0, i+1)
		for j := 0; j < i; j++ {
			ands = append(ands, Eq(keys[j].Col.col(), drops.Param{Value: vals[j]}))
		}
		op := ">"
		if k.Desc {
			op = "<"
		}
		ands = append(ands, binOp(k.Col.col(), op, drops.Param{Value: vals[i]}))
		ors[i] = And(ands...)
	}
	return Or(ors...)
}

// Page is one page of an entity query.
type Page[T any] struct {
	Items []T
	// Next resumes after the last item, and is empty when this page
	// is the last.
	Next Cursor
}

// Page returns up to size rows after the cursor in spec's order, and
// the cursor for the next page. Every key of spec must be a column the
// entity binds to a field.
func (q *EntityQuery[T]) Page(ctx context.Context, spec CursorSpec, after Cursor, size int) (Page[T], error) {
	var out Page[T]
	if size < 1 {
		return out, fmt.Errorf("drops/duckdb: page size %d", size)
	}
	fields := make([][]int, len(spec.keys))
	for i, k := range spec.keys {
		key := k.Col.col().key()
		for _, cf := range q.e.colFields {
			if cf.col.key() == key {
				fields[i] = cf.field
			}
		}
		if fields[i] == nil {
			return out, fmt.Errorf("%w: key column %q is not bound to a field of the entity", ErrBadCursor, key.name)
		}
	}
	cp := *q.sb
	cp.orderBy = nil
	cp.wheres = append([]drops.Expression(nil), q.sb.wheres...)
	cp.After(spec, after).OrderByCursor(spec).Limit(int64(size) + 1)
	if err := cp.Scan(ctx, &out.Items); err != nil {
		return Page[T]{}, err
	}
	if len(out.Items) <= size {
		return out, nil
	}
	out.Items = out.Items[:size]
	last := reflect.ValueOf(&out.Items[size-1]).Elem()
	vals := make([]any, len(fields))
	for i, f := range fields {
		vals[i] = last.FieldByIndex(f).Interface()
	}
	next, err := EncodeCursor(spec, vals...)
	if err != nil {
		return Page[T]{}, err
	}
	out.Next = next
	return out, nil
}
