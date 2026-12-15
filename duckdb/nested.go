package duckdb

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/bernardoforcillo/drops"
)

// Nested types: LIST, fixed-size ARRAY, MAP and STRUCT.
//
// Each has a Go type of this package as its column value, for the same
// reason UUIDString exists: what DuckDB's driver hands back is not the
// type the column means. A LIST arrives as []any, a MAP as the driver's
// own ordered-map type, and neither scans into a typed slice or map.
// The types here convert on Scan, and on the way in they render as the
// SQL the engine accepts — a MAP or a STRUCT cannot be bound as a
// parameter at all, so they are written as literals whose leaves are
// bound.

// valueExpr is implemented by a column value that has to be written as
// an expression rather than bound as one parameter. columnValue asks
// for it before binding, and passes the column so a STRUCT can render
// its fields in the order the column declares them.
type valueExpr interface {
	valueExpr(c *Column) drops.Expression
}

// List declares a LIST column of the element type elem constructs:
//
//	duckdb.List("tags", duckdb.Varchar)   // VARCHAR[], values ListOf[string]
//	duckdb.List("scores", duckdb.Integer) // INTEGER[], values ListOf[int32]
//
// Taking the element's constructor rather than a type name ties the
// SQL element type to the Go one. They have to agree: DuckDB's driver
// binds a []int64 into an INTEGER[] by refusing it.
func List[T any](name string, elem func(name string) *Col[T]) *Col[ListOf[T]] {
	et := elem(name).typ
	return newCol[ListOf[T]](name, simpleType(et.TypeSQL()+"[]"))
}

// Array declares a fixed-size ARRAY column — INTEGER[3] — of the
// element type elem constructs. Values are ListOf[T]; DuckDB rejects
// one of the wrong length.
func Array[T any](name string, elem func(name string) *Col[T], size int) *Col[ListOf[T]] {
	if size < 1 {
		panic(fmt.Sprintf("drops/duckdb: ARRAY column %q needs a positive size, got %d", name, size))
	}
	et := elem(name).typ
	return newCol[ListOf[T]](name, simpleType(et.TypeSQL()+"["+strconv.Itoa(size)+"]"))
}

// Map declares a MAP(K, V) column from the key and value constructors.
func Map[K comparable, V any](name string, key func(string) *Col[K], value func(string) *Col[V]) *Col[MapOf[K, V]] {
	kt, vt := key(name).typ, value(name).typ
	return newCol[MapOf[K, V]](name, simpleType("MAP("+kt.TypeSQL()+", "+vt.TypeSQL()+")"))
}

// StructField is one field of a STRUCT column.
type StructField struct {
	Name string
	Type string // SQL type text, e.g. "INTEGER" or "VARCHAR[]"
}

// Field declares a STRUCT field. typeSQL is SQL text.
func Field(name, typeSQL string) StructField {
	mustIdent("struct field", name)
	return StructField{Name: name, Type: typeSQL}
}

// Struct declares a STRUCT column with the given fields, in order.
// Values are StructOf: a map from field name to value.
func Struct(name string, fields ...StructField) *Col[StructOf] {
	if len(fields) == 0 {
		panic(fmt.Sprintf("drops/duckdb: STRUCT column %q needs at least one field", name))
	}
	return newCol[StructOf](name, structType{fields: append([]StructField(nil), fields...)})
}

type structType struct{ fields []StructField }

func (s structType) TypeSQL() string {
	var sb strings.Builder
	sb.WriteString("STRUCT(")
	for i, f := range s.fields {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(drops.StdQuoteIdent(f.Name))
		sb.WriteByte(' ')
		sb.WriteString(f.Type)
	}
	sb.WriteByte(')')
	return sb.String()
}

// ListOf is a LIST or ARRAY value. It binds as a slice, which DuckDB's
// driver accepts for a list whose element type matches T, and scans
// from the []any the driver produces, converting each element.
type ListOf[T any] []T

// Value implements driver.Valuer.
func (l ListOf[T]) Value() (driver.Value, error) {
	if l == nil {
		return nil, nil
	}
	return []T(l), nil
}

// Scan implements sql.Scanner.
func (l *ListOf[T]) Scan(src any) error {
	if src == nil {
		*l = nil
		return nil
	}
	if direct, ok := src.([]T); ok {
		*l = append(ListOf[T](nil), direct...)
		return nil
	}
	rv := reflect.ValueOf(src)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return fmt.Errorf("drops/duckdb: cannot scan %T into a ListOf[%s]", src, typeName[T]())
	}
	out := make(ListOf[T], rv.Len())
	for i := range out {
		v, err := convertTo[T](rv.Index(i).Interface())
		if err != nil {
			return fmt.Errorf("drops/duckdb: list element %d: %w", i, err)
		}
		out[i] = v
	}
	*l = out
	return nil
}

// MapOf is a MAP value.
//
// It cannot be bound as a parameter — DuckDB's driver binds no map —
// so a MapOf given to Val renders as the literal MAP {$1: $2, ...},
// keys in sorted order so the same map renders the same statement. On
// Scan it accepts the driver's ordered map, anything with Keys() and
// Values(), or a Go map.
type MapOf[K comparable, V any] map[K]V

func (m MapOf[K, V]) valueExpr(*Column) drops.Expression {
	if m == nil {
		return drops.Raw("NULL")
	}
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("MAP {")
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.AddArg(k)
			b.WriteString(": ")
			writeNestedValue(b, m[k])
		}
		b.WriteByte('}')
	})
}

// Scan implements sql.Scanner.
func (m *MapOf[K, V]) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}
	keys, vals, ok := mapEntries(src)
	if !ok {
		return fmt.Errorf("drops/duckdb: cannot scan %T into a MapOf[%s, %s]", src, typeName[K](), typeName[V]())
	}
	out := make(MapOf[K, V], len(keys))
	for i := range keys {
		k, err := convertTo[K](keys[i])
		if err != nil {
			return fmt.Errorf("drops/duckdb: map key: %w", err)
		}
		v, err := convertTo[V](vals[i])
		if err != nil {
			return fmt.Errorf("drops/duckdb: map value for %v: %w", k, err)
		}
		out[k] = v
	}
	*m = out
	return nil
}

// mapEntries reads a map-shaped value as parallel key and value lists.
// The driver's ordered map has its accessors on the pointer, and
// arrives as a value, so it is copied somewhere addressable first.
func mapEntries(src any) (keys, vals []any, ok bool) {
	type entries interface {
		Keys() []any
		Values() []any
	}
	if e, isE := src.(entries); isE {
		return e.Keys(), e.Values(), true
	}
	rv := reflect.ValueOf(src)
	if rv.Kind() == reflect.Map {
		for _, k := range rv.MapKeys() {
			keys = append(keys, k.Interface())
			vals = append(vals, rv.MapIndex(k).Interface())
		}
		return keys, vals, true
	}
	p := reflect.New(rv.Type())
	p.Elem().Set(rv)
	if e, isE := p.Interface().(entries); isE {
		return e.Keys(), e.Values(), true
	}
	return nil, nil, false
}

// StructOf is a STRUCT value: field name to value.
//
// Like MapOf it cannot be bound; given to Val it renders as the literal
// {'field': $1, ...} with the fields in the order the column declares
// them — DuckDB matches a struct literal to a STRUCT column by
// position, so the order of a Go map, which is none, cannot be used. A
// field the value lacks is written as NULL; a key the column does not
// declare is refused when the statement renders.
type StructOf map[string]any

func (s StructOf) valueExpr(c *Column) drops.Expression {
	if s == nil {
		return drops.Raw("NULL")
	}
	var names []string
	var st structType
	declaredType := false
	if c != nil {
		st, declaredType = c.typ.(structType)
	}
	if declaredType {
		declared := map[string]bool{}
		for _, f := range st.fields {
			names = append(names, f.Name)
			declared[f.Name] = true
		}
		for k := range s {
			if !declared[k] {
				panic(fmt.Sprintf("drops/duckdb: STRUCT column %q has no field %q", c.name, k))
			}
		}
	} else {
		for k := range s {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteByte('{')
		for i, n := range names {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteLiteral(n))
			b.WriteString(": ")
			v, present := s[n]
			if !present {
				b.WriteString("NULL")
				continue
			}
			writeNestedValue(b, v)
		}
		b.WriteByte('}')
	})
}

// Scan implements sql.Scanner.
func (s *StructOf) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*s = nil
		return nil
	case map[string]any:
		*s = StructOf(v)
		return nil
	}
	return fmt.Errorf("drops/duckdb: cannot scan %T into a StructOf", src)
}

// writeNestedValue writes a leaf of a MAP or STRUCT literal: a nested
// MapOf or StructOf as its own literal, anything else bound. A nested
// StructOf has no column to take its field order from, so its fields
// are written sorted by name; declare the inner STRUCT's fields in
// that order, or write the value with ValExpr.
func writeNestedValue(b *drops.Builder, v any) {
	switch x := v.(type) {
	case valueExpr:
		x.valueExpr(nil).WriteSQL(b)
	case drops.Expression:
		x.WriteSQL(b)
	default:
		b.AddArg(v)
	}
}

// convertTo converts one element the driver produced into T: directly
// when it already is one, through T's Scan when T is a Scanner (a list
// of lists), and by reflection between numeric kinds — the driver
// reports an INTEGER[] element as int32, a BIGINT one as int64.
func convertTo[T any](v any) (T, error) {
	var zero T
	if v == nil {
		return zero, nil
	}
	if t, ok := v.(T); ok {
		return t, nil
	}
	var out T
	if sc, ok := any(&out).(sql.Scanner); ok {
		if err := sc.Scan(v); err != nil {
			return zero, err
		}
		return out, nil
	}
	rv := reflect.ValueOf(v)
	tt := reflect.TypeOf(zero)
	if tt != nil && rv.Type().ConvertibleTo(tt) && numericOrString(rv.Kind()) == numericOrString(tt.Kind()) {
		return rv.Convert(tt).Interface().(T), nil
	}
	return zero, fmt.Errorf("cannot convert %T to %s", v, typeName[T]())
}

func numericOrString(k reflect.Kind) string {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.String:
		return "string"
	}
	return k.String()
}

func typeName[T any]() string {
	var zero T
	if t := reflect.TypeOf(zero); t != nil {
		return t.String()
	}
	return reflect.TypeOf(&zero).Elem().String()
}

// List functions.

// ListContains renders list_contains(list, v).
func ListContains(list, v any) drops.Expression { return Func("list_contains", list, v) }

// ListLen renders len(list).
func ListLen(list any) drops.Expression { return Func("len", list) }

// ListElement renders list[i], 1-based as DuckDB counts.
func ListElement(list any, i int) drops.Expression {
	l := operand(list)
	return drops.ExprFunc(func(b *drops.Builder) {
		writeOperand(b, l)
		b.WriteByte('[')
		b.WriteString(strconv.Itoa(i))
		b.WriteByte(']')
	})
}

// Unnest renders unnest(list): one row per element.
func Unnest(list any) drops.Expression { return Func("unnest", list) }

// StructExtract renders struct.field.
func StructExtract(s any, field string) drops.Expression {
	x := operand(s)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteByte('(')
		writeOperand(b, x)
		b.WriteString(").")
		b.WriteIdent(field)
	})
}

// MapGet renders map[key] — the value under key, or NULL.
func MapGet(m, key any) drops.Expression {
	x, k := operand(m), operand(key)
	return drops.ExprFunc(func(b *drops.Builder) {
		writeOperand(b, x)
		b.WriteByte('[')
		writeOperand(b, k)
		b.WriteByte(']')
	})
}
