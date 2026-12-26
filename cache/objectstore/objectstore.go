// Package objectstore adapts a Drops storage.Store to cache.Cache.
// Use storage.OpenFiles for local disk or a bucket for shared results.
package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/bernardoforcillo/drops/cache"
	"github.com/bernardoforcillo/drops/storage"
)

// Cache owns no store resources. A prefix must be reserved for disposable
// objects. Expiry is logical: use a lifecycle policy for physical cleanup.
type Cache struct {
	mu     sync.RWMutex
	store  storage.Store
	prefix string
	closed bool
}

var _ cache.Cache = (*Cache)(nil)

// New scopes all entries to prefix. The caller retains ownership of store.
func New(store storage.Store, prefix string) (*Cache, error) {
	if store == nil {
		return nil, errors.New("objectstore: store required")
	}
	if err := storage.CheckKey(prefix); err != nil {
		return nil, err
	}
	return &Cache{store: store, prefix: prefix}, nil
}

func (c *Cache) key(key string) (string, error) {
	if key == "" {
		return "", cache.ErrInvalidKey
	}
	return fmt.Sprintf("%s/%x", c.prefix, sha256.Sum256([]byte(key))), nil
}

func (c *Cache) Ping(ctx context.Context) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return cache.ErrClosed
	}
	obj, err := c.store.Get(ctx, c.prefix+"/health")
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return obj.Close()
}

func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

// Store expiry and payload atomically in one object. Zero means no expiry.
func (c *Cache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return cache.ErrClosed
	}
	name, err := c.key(key)
	if err != nil {
		return err
	}
	var header [8]byte
	if ttl != 0 {
		binary.BigEndian.PutUint64(header[:], uint64(time.Now().Add(ttl).UnixNano()))
	}
	return c.store.Put(ctx, name, io.MultiReader(bytes.NewReader(header[:]), bytes.NewReader(value)), storage.Options{})
}

func (c *Cache) Get(ctx context.Context, key string) ([]byte, error) {
	value, _, err := c.GetWithTTL(ctx, key)
	return value, err
}

// GetWithTTL lets a tiered cache promote a hit without a second object read.
func (c *Cache) GetWithTTL(ctx context.Context, key string) ([]byte, time.Duration, error) {
	return c.read(ctx, key, true)
}

func (c *Cache) TTL(ctx context.Context, key string) (time.Duration, error) {
	_, ttl, err := c.read(ctx, key, false)
	return ttl, err
}

func (c *Cache) Exists(ctx context.Context, key string) (bool, error) {
	_, err := c.TTL(ctx, key)
	if errors.Is(err, cache.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (c *Cache) read(ctx context.Context, key string, body bool) ([]byte, time.Duration, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil, 0, cache.ErrClosed
	}
	name, err := c.key(key)
	if err != nil {
		return nil, 0, err
	}
	obj, err := c.store.Get(ctx, name)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, 0, cache.ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	defer obj.Close()
	var header [8]byte
	if _, err := io.ReadFull(obj, header[:]); err != nil {
		return nil, 0, err
	}
	expiry := int64(binary.BigEndian.Uint64(header[:]))
	var value []byte
	if body && (expiry == 0 || time.Now().UnixNano() < expiry) {
		value, err = io.ReadAll(obj)
		if err != nil {
			return nil, 0, err
		}
		if obj.Size >= 0 && int64(len(value))+8 != obj.Size {
			return nil, 0, io.ErrUnexpectedEOF
		}
	}
	if expiry == 0 {
		return value, -1, nil
	}
	ttl := time.Until(time.Unix(0, expiry))
	if ttl <= 0 {
		return nil, 0, cache.ErrNotFound
	}
	return value, ttl, nil
}

func (c *Cache) Delete(ctx context.Context, keys ...string) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, cache.ErrClosed
	}
	count := 0
	for _, key := range keys {
		name, err := c.key(key)
		if err != nil {
			return count, err
		}
		obj, err := c.store.Get(ctx, name)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return count, err
		}
		var header [8]byte
		_, err = io.ReadFull(obj, header[:])
		if err = errors.Join(err, obj.Close()); err != nil {
			return count, err
		}
		if err := c.store.Delete(ctx, name); err != nil {
			return count, err
		}
		expiry := int64(binary.BigEndian.Uint64(header[:]))
		if expiry == 0 || time.Now().UnixNano() < expiry {
			count++
		}
	}
	return count, nil
}
