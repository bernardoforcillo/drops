package olap

import (
	"encoding/json"
	"reflect"
	"strconv"
)

// A sizer returns the same charge as marshaling a value to JSON, without
// encoding records made of scalars and strings. Its fields are bound once to
// a scratch value. Other types, and strings that need escaping, are encoded.
// A sizer belongs to one operator and is not safe for concurrent use.
type sizer[T any] struct {
	op      *operator
	scratch *T
	fixed   int
	fields  []reflect.Value
	digits  [64]byte
	flat    bool
}

func newSizer[T any](op *operator) *sizer[T] {
	s := &sizer[T]{op: op, scratch: new(T)}
	if !s.bind(reflect.ValueOf(s.scratch).Elem()) {
		return s
	}
	// Punctuation and names are the same for every value of a flat type.
	data, err := json.Marshal(*s.scratch)
	if err != nil {
		return s
	}
	variable, ok := s.variable()
	s.fixed = len(data) - variable
	s.flat = ok
	return s
}

func (s *sizer[T]) bind(v reflect.Value) bool {
	if customJSON(v.Type()) {
		return false
	}
	switch v.Kind() {
	case reflect.Bool, reflect.String, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		s.fields = append(s.fields, v)
		return true
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			field := v.Type().Field(i)
			if !field.IsExported() || field.Anonymous || field.Tag.Get("json") != "" || !s.bind(v.Field(i)) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *sizer[T]) variable() (int, bool) {
	total := 0
	for _, field := range s.fields {
		switch field.Kind() {
		case reflect.Bool:
			total += 5
			if field.Bool() {
				total--
			}
		case reflect.String:
			text := field.String()
			if !plainJSON(text) {
				return 0, false
			}
			total += len(text) + 2
		case reflect.Float32, reflect.Float64:
			f := field.Float()
			// JSON switches to exponents outside this range. NaN fails both tests.
			if f != 0 && !(f >= 1e-6 && f < 1e21) && !(f <= -1e-6 && f > -1e21) {
				return 0, false
			}
			total += len(strconv.AppendFloat(s.digits[:0], f, 'f', -1, field.Type().Bits()))
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			n := field.Int()
			if n < 0 {
				// Negating the minimum wraps to the correct magnitude.
				total += 1 + decimalLength(-uint64(n))
			} else {
				total += decimalLength(uint64(n))
			}
		default:
			total += decimalLength(field.Uint())
		}
	}
	return total, true
}

func (s *sizer[T]) charge(value T) (int64, error) {
	if s.flat {
		*s.scratch = value
		if n, ok := s.variable(); ok {
			return encodedCharge[T](s.fixed + n), nil
		}
	}
	return charge(value)
}

func (s *sizer[T]) measure(value T) (int64, error) {
	n, err := s.charge(value)
	if err != nil && s.op.budget.MemoryBytes == 0 && s.op.query.budget.MemoryBytes == 0 {
		// Unbounded analysis must also accept values without a JSON encoding.
		return encodedCharge[T](0), nil
	}
	return n, err
}

func plainJSON(text string) bool {
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c < 0x20, c >= 0x7f, c == '"', c == '\\', c == '<', c == '>', c == '&':
			return false
		}
	}
	return true
}

func decimalLength(n uint64) int {
	length := 1
	for n >= 10 {
		n /= 10
		length++
	}
	return length
}
