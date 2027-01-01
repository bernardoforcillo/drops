// Package cache defines a small, driver-agnostic Cache interface and
// the supporting hook / error contract.
//
// Use [LoadJSON] to cache a read-only result that round-trips through
// JSON. The caller chooses the key and invalidates it after writes.
// For SQL builders, [github.com/bernardoforcillo/drops/engine.ResultCache]
// derives keys from statements and tracks table dependencies.
//
// The memory backend uses FIFO eviction and TTLs. Other backends include
// Redis, Memcached, Cloudflare Workers KV and objectstore for files or
// buckets. Compose them with tiered.New. For RAM, disk and a bucket,
// use memory as L1 and a disk and bucket pair as L2.
package cache
