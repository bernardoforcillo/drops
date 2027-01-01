package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"sync"
)

// The stored form of a result.
//
// encoding/gob does most of it, and on its own it is not safe for rows.
// It leaves out a struct field that is zero, looking through pointers to
// decide, so a *int64 column holding 0 comes back nil: the row said 0
// and the cache says NULL. It ignores unexported fields, so a type that
// keeps its value in one comes back empty. And it matches structs by
// field name, so an entry written for another struct, or by an earlier
// release, fills what it can and leaves the rest zero. None of the three
// is an error.
//
// So an entry also carries one bit for each pointer and slice, saying
// whether it was nil, and the shape of the type it was written from. A
// value that gob would lose part of is refused, and a refused value is
// not cached.

// resultMagic opens every entry. gob never starts with a zero byte, so
// an entry from before this format is not mistaken for one.
const resultMagic = "\x00drops1"

var (
	errNotCacheable = errors.New("drops/engine: value cannot be cached without losing part of it")
	errForeignEntry = errors.New("drops/engine: cache entry does not hold this type")
)

func encodeResult(v reflect.Value) ([]byte, error) {
	s := shapeOf(v.Type())
	var nils bitset
	if s.marked {
		if err := markNils(v, &nils, false); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	buf.WriteString(resultMagic)
	buf.WriteString(s.id)
	buf.Write(binary.AppendUvarint(nil, uint64(len(nils.b))))
	buf.Write(nils.b)
	if err := gob.NewEncoder(&buf).EncodeValue(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeResult sets dest from an entry, or leaves it alone and returns
// an error.
func decodeResult(data []byte, dest reflect.Value) error {
	s := shapeOf(dest.Type())
	rest, ok := bytes.CutPrefix(data, []byte(resultMagic+s.id))
	if !ok {
		return errForeignEntry
	}
	n, used := binary.Uvarint(rest)
	if used <= 0 || n > uint64(len(rest)-used) {
		return errForeignEntry
	}
	nils := bitset{b: rest[used : used+int(n)]}
	// Into a new value: gob does not clear what an entry leaves out.
	fresh := reflect.New(dest.Type())
	if err := gob.NewDecoder(bytes.NewReader(rest[used+int(n):])).DecodeValue(fresh); err != nil {
		return err
	}
	if s.marked {
		if err := markNils(fresh.Elem(), &nils, true); err != nil {
			return err
		}
	}
	dest.Set(fresh.Elem())
	return nil
}

// bitset is written once in order and read back in the same order.
type bitset struct {
	b []byte
	n int
}

func (s *bitset) put(on bool) {
	if s.n%8 == 0 {
		s.b = append(s.b, 0)
	}
	if on {
		s.b[s.n/8] |= 1 << (s.n % 8)
	}
	s.n++
}

func (s *bitset) next() (bool, error) {
	if s.n/8 >= len(s.b) {
		return false, io.ErrUnexpectedEOF
	}
	on := s.b[s.n/8]&(1<<(s.n%8)) != 0
	s.n++
	return on, nil
}

// markNils walks v in a fixed order, recording for each pointer and
// slice whether it is set, or restoring it.
func markNils(v reflect.Value, bits *bitset, restore bool) error {
	t := v.Type()
	if opaque(t) {
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Slice:
		set := !v.IsNil()
		if !restore {
			bits.put(set)
		} else {
			want, err := bits.next()
			if err != nil {
				return err
			}
			switch {
			case !want:
				v.Set(reflect.Zero(t))
			case !set && v.Kind() == reflect.Pointer:
				v.Set(reflect.New(t.Elem()))
			case !set:
				v.Set(reflect.MakeSlice(t, 0, 0))
			}
			set = want
		}
		if !set {
			return nil
		}
		if v.Kind() == reflect.Pointer {
			return markNils(v.Elem(), bits, restore)
		}
		return markItems(v, bits, restore)
	case reflect.Array:
		return markItems(v, bits, restore)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if !t.Field(i).IsExported() {
				if !restore && !v.Field(i).IsZero() {
					return fmt.Errorf("%w: unexported field %s.%s", errNotCacheable, t, t.Field(i).Name)
				}
				continue
			}
			if err := markNils(v.Field(i), bits, restore); err != nil {
				return err
			}
		}
	case reflect.Map:
		return markMap(v, bits, restore)
	case reflect.Interface:
		if !restore && !v.IsNil() && shapeOf(v.Elem().Type()).marked {
			return fmt.Errorf("%w: %s inside an interface", errNotCacheable, v.Elem().Type())
		}
	case reflect.Chan, reflect.Func:
		if !restore && !v.IsNil() {
			return fmt.Errorf("%w: %s", errNotCacheable, t)
		}
	}
	return nil
}

func markItems(v reflect.Value, bits *bitset, restore bool) error {
	if !shapeOf(v.Type().Elem()).marked {
		return nil
	}
	for i := 0; i < v.Len(); i++ {
		if err := markNils(v.Index(i), bits, restore); err != nil {
			return err
		}
	}
	return nil
}

func markMap(v reflect.Value, bits *bitset, restore bool) error {
	t := v.Type()
	if v.Len() == 0 || !shapeOf(t.Elem()).marked && !shapeOf(t.Key()).marked {
		return nil
	}
	keys := v.MapKeys()
	switch {
	case t.Key().Kind() == reflect.String:
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	case keys[0].CanInt():
		sort.Slice(keys, func(i, j int) bool { return keys[i].Int() < keys[j].Int() })
	default:
		return fmt.Errorf("%w: %s", errNotCacheable, t)
	}
	for _, k := range keys {
		item := reflect.New(t.Elem()).Elem()
		item.Set(v.MapIndex(k))
		if err := markNils(item, bits, restore); err != nil {
			return err
		}
		if restore {
			v.SetMapIndex(k, item)
		}
	}
	return nil
}

var (
	gobEncoderType      = reflect.TypeOf((*gob.GobEncoder)(nil)).Elem()
	binaryMarshalerType = reflect.TypeOf((*encoding.BinaryMarshaler)(nil)).Elem()
)

// opaque reports whether t encodes itself, as time.Time does.
func opaque(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface {
		return false
	}
	for _, as := range []reflect.Type{gobEncoderType, binaryMarshalerType} {
		if t.Implements(as) || reflect.PointerTo(t).Implements(as) {
			return true
		}
	}
	return false
}

// shape is what the codec needs to know about a type.
type shape struct {
	id     string // digest of the type's structure, in hex
	marked bool   // markNils has something to do in it
}

var shapes sync.Map // reflect.Type -> *shape

func shapeOf(t reflect.Type) *shape {
	if s, ok := shapes.Load(t); ok {
		return s.(*shape)
	}
	var b bytes.Buffer
	describe(&b, t, map[reflect.Type]bool{})
	sum := sha256.Sum256(b.Bytes())
	s, _ := shapes.LoadOrStore(t, &shape{id: hex.EncodeToString(sum[:16]), marked: needsMarks(t)})
	return s.(*shape)
}

// describe writes t's structure down to the basic kinds, so that two
// releases agree on it exactly when a value means the same in both.
func describe(b *bytes.Buffer, t reflect.Type, seen map[reflect.Type]bool) {
	fmt.Fprintf(b, "%s %s %s;", t.PkgPath(), t, t.Kind())
	if seen[t] || opaque(t) {
		return
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Map:
		describe(b, t.Key(), seen)
		describe(b, t.Elem(), seen)
	case reflect.Pointer, reflect.Slice, reflect.Array:
		describe(b, t.Elem(), seen)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if f := t.Field(i); f.IsExported() {
				fmt.Fprintf(b, "%s=", f.Name)
				describe(b, f.Type, seen)
			}
		}
		b.WriteByte('}')
	}
}

func needsMarks(t reflect.Type) bool {
	if opaque(t) {
		return false
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface, reflect.Chan, reflect.Func:
		return true
	case reflect.Array:
		return needsMarks(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if f := t.Field(i); !f.IsExported() || needsMarks(f.Type) {
				return true
			}
		}
	}
	return false
}
