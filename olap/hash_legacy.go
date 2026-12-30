//go:build !go1.24

package olap

import "hash/maphash"

var hashSeed = maphash.MakeSeed()

// keyHash covers plain strings and integers before Go 1.24. Other keys report
// false, which keeps them in a single partition.
func keyHash[K comparable](key K) (uint64, bool) {
	var n uint64
	switch k := any(key).(type) {
	case string:
		return maphash.String(hashSeed, k), true
	case int:
		n = uint64(k)
	case int32:
		n = uint64(k)
	case int64:
		n = uint64(k)
	case uint32:
		n = uint64(k)
	case uint64:
		n = k
	default:
		return 0, false
	}
	n = (n ^ n>>30) * 0xbf58476d1ce4e5b9
	n = (n ^ n>>27) * 0x94d049bb133111eb
	return n ^ n>>31, true
}
