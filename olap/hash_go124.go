//go:build go1.24

package olap

import "hash/maphash"

var hashSeed = maphash.MakeSeed()

// keyHash is consistent with == for the life of the process.
func keyHash[K comparable](key K) (uint64, bool) {
	return maphash.Comparable(hashSeed, key), true
}
