package olap

import (
	"encoding"
	"encoding/json"
	"reflect"
	"slices"
	"sync"
	"unicode/utf8"
)

// Flat records can be checked once for lossless JSON representation.
// Custom codecs, hidden fields and ambiguous tags use the general
// round-trip check. Strings still require per-value UTF-8 validation.
var blockShapes sync.Map

type blockShape struct {
	safe    bool
	strings [][]int
}

func customJSON(t reflect.Type) bool {
	ptr := reflect.PointerTo(t)
	return ptr.Implements(jsonMarshaler) || ptr.Implements(jsonUnmarshaler) ||
		ptr.Implements(textMarshaler) || ptr.Implements(textUnmarshaler)
}

func inspectShape(t reflect.Type, path []int, shape *blockShape) bool {
	if len(path) > 8 {
		return false
	}
	if customJSON(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	case reflect.String:
		shape.strings = append(shape.strings, path)
		return true
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if !field.IsExported() || field.Anonymous {
				return false
			}
			typ := field.Type
			if tag := field.Tag.Get("json"); tag != "" {
				if tag != ",omitempty" || typ.Kind() != reflect.Pointer {
					return false
				}
				typ = typ.Elem()
			}
			if !inspectShape(typ, append(slices.Clone(path), i), shape) {
				return false
			}
		}
		return true
	}
	return false
}

var (
	jsonMarshaler   = reflect.TypeFor[json.Marshaler]()
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textMarshaler   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

func blockValue[T any](value T) ([]byte, error) {
	t := reflect.TypeFor[T]()
	cached, ok := blockShapes.Load(t)
	if !ok {
		shape := blockShape{}
		shape.safe = inspectShape(t, nil, &shape)
		cached, _ = blockShapes.LoadOrStore(t, shape)
	}
	shape := cached.(blockShape)
	if !shape.safe {
		return encode(value)
	}
	v := reflect.ValueOf(value)
	for _, path := range shape.strings {
		field, err := v.FieldByIndexErr(path)
		if err != nil {
			continue
		}
		if field.Kind() == reflect.Pointer {
			if field.IsNil() {
				continue
			}
			field = field.Elem()
		}
		if !utf8.ValidString(field.String()) {
			return nil, ErrSpillValue
		}
	}
	return json.Marshal(value)
}
