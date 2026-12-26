package cache

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Loader supplies a value on a cache miss.
type Loader func(context.Context) ([]byte, error)

// LoadJSON caches a read-only query or search result on any backend.
// Use a key that includes the database, tenant, query parameters and
// result schema version. Use only types that round-trip through JSON.
// A nil backend disables caching. Delete the key after a relevant write.
func LoadJSON[T any](ctx context.Context, backend Cache, key string, ttl time.Duration, read func(context.Context) (T, error)) (T, error) {
	if backend == nil {
		return read(ctx)
	}
	var result T
	load := func(ctx context.Context) ([]byte, error) {
		value, err := read(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}
	var data []byte
	var err error
	if tier, ok := backend.(interface {
		GetOrLoad(context.Context, string, time.Duration, Loader) ([]byte, error)
	}); ok {
		data, err = tier.GetOrLoad(ctx, key, ttl, load)
	} else {
		data, err = backend.Get(ctx, key)
		if errors.Is(err, ErrNotFound) {
			data, err = load(ctx)
			if err == nil {
				err = backend.Set(ctx, key, data, ttl)
			}
		}
	}
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(data, &result); err != nil {
		var zero T
		return zero, err
	}
	return result, nil
}
