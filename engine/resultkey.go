package engine

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"math"
	"reflect"
	"time"
)

// ResultKey returns the cache key of a statement, and false when an
// argument has no stable encoding.
//
// The key is a tenant-isolation boundary and not only a lookup shortcut.
// Two tenants asking one question send the same SQL, and the only thing
// that separates their rows is a bound argument, so:
//
//   - each argument is encoded with its dynamic type. An application
//     holding one customer id as "7" and another as int64(7) has two
//     customers;
//   - a [driver.Valuer] is encoded as the value it sends. Its printed
//     form may be redacted, and then every value prints the same;
//   - pointers are followed wherever they are. An address is reused once
//     its value is collected, and would hand the entry on;
//   - everything is length-prefixed, so no value spells out its
//     neighbours;
//   - the digest is not truncated. A collision does not corrupt an
//     entry, it answers one tenant with another's rows.
func ResultKey(table, sql string, args []any) (string, bool) {
	h := sha256.New()
	hashString(h, sql)
	for _, a := range args {
		if !hashArg(h, a) {
			return "", false
		}
	}
	return "drops:" + table + ":q:" + hex.EncodeToString(h.Sum(nil)), true
}

func hashUint(h hash.Hash, tag byte, n uint64) {
	var b [9]byte
	b[0] = tag
	binary.BigEndian.PutUint64(b[1:], n)
	h.Write(b[:])
}

func hashString(h hash.Hash, s string) {
	hashUint(h, 's', uint64(len(s)))
	h.Write([]byte(s))
}

func hashArg(h hash.Hash, a any) bool {
	hashString(h, fmt.Sprintf("%T", a))
	return hashValue(h, reflect.ValueOf(a), 0)
}

var (
	valuerType = reflect.TypeOf((*driver.Valuer)(nil)).Elem()
	timeType   = reflect.TypeOf(time.Time{})
)

// maxHashDepth stops a value that contains itself.
const maxHashDepth = 32

func hashValue(h hash.Hash, v reflect.Value, depth int) bool {
	if depth > maxHashDepth {
		return false
	}
	if !v.IsValid() {
		hashUint(h, 'n', 0)
		return true
	}
	kind := v.Kind()
	if (kind == reflect.Pointer || kind == reflect.Interface) && v.IsNil() {
		hashUint(h, 'n', 0)
		return true
	}
	if v.CanInterface() {
		if v.Type() == timeType {
			hashString(h, v.Interface().(time.Time).Round(0).String())
			return true
		}
		if kind != reflect.Interface && v.Type().Implements(valuerType) {
			sent, err := v.Interface().(driver.Valuer).Value()
			if err != nil {
				return false
			}
			if _, again := sent.(driver.Valuer); again {
				return false
			}
			hashString(h, fmt.Sprintf("%T", sent))
			return hashValue(h, reflect.ValueOf(sent), depth+1)
		}
	}
	switch kind {
	case reflect.Bool:
		n := uint64(0)
		if v.Bool() {
			n = 1
		}
		hashUint(h, 'b', n)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		hashUint(h, 'i', uint64(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		hashUint(h, 'u', v.Uint())
	case reflect.Float32, reflect.Float64:
		hashUint(h, 'f', math.Float64bits(v.Float()))
	case reflect.String:
		hashString(h, v.String())
	case reflect.Pointer:
		return hashValue(h, v.Elem(), depth+1)
	case reflect.Interface:
		hashString(h, v.Elem().Type().String())
		return hashValue(h, v.Elem(), depth+1)
	case reflect.Slice, reflect.Array:
		if kind == reflect.Slice {
			if v.IsNil() {
				hashUint(h, 'n', 0)
				return true
			}
			if v.Type().Elem().Kind() == reflect.Uint8 {
				hashUint(h, 'x', uint64(v.Len()))
				h.Write(v.Bytes())
				return true
			}
		}
		hashUint(h, 'l', uint64(v.Len()))
		for i := 0; i < v.Len(); i++ {
			if !hashValue(h, v.Index(i), depth+1) {
				return false
			}
		}
	case reflect.Struct:
		hashUint(h, 't', uint64(v.NumField()))
		for i := 0; i < v.NumField(); i++ {
			if !hashValue(h, v.Field(i), depth+1) {
				return false
			}
		}
	default: // maps, channels, functions
		return false
	}
	return true
}

// maxPlainKey leaves room for a prefix the backend adds: Memcached
// refuses a key of more than 250 bytes, prefix included.
const maxPlainKey = 150

// backendKey is key in a form every backend accepts. One that Memcached
// would refuse, for its length or for a space in it, is replaced by its
// hash. A refused key is worse than a miss: it fails the whole Delete it
// is part of, and the entries beside it stay.
func backendKey(key string) string {
	plain := len(key) <= maxPlainKey
	for i := 0; plain && i < len(key); i++ {
		plain = key[i] > ' ' && key[i] != 0x7f
	}
	if plain {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "drops:#" + hex.EncodeToString(sum[:])
}
