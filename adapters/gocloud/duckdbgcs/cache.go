package duckdbgcs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	gcs "cloud.google.com/go/storage"
	"github.com/bernardoforcillo/drops/storage"
)

// CacheOptions configure one snapshot per cache. DiskDir holds a copy
// even when the file fits in MemoryBytes. Database.MaxBytes bounds both tiers.
type CacheOptions struct {
	TTL         time.Duration
	MemoryBytes int64
	DiskDir     string
}

// Cache is safe to share across requests. Close it on service shutdown.
type Cache struct {
	mu               sync.Mutex
	options          CacheOptions
	dir              string
	closed           bool
	bucket           *gcs.BucketHandle
	key              string
	generation, size int64
	expires          time.Time
	data             []byte
}

func NewCache(options CacheOptions) (*Cache, error) {
	if options.TTL <= 0 || options.MemoryBytes < 0 || (options.MemoryBytes == 0 && options.DiskDir == "") {
		return nil, errors.New("duckdbgcs: positive TTL and memory or disk cache required")
	}
	c := &Cache{options: options}
	if options.DiskDir != "" {
		dir, err := os.MkdirTemp(options.DiskDir, "drops-cache-")
		if err != nil {
			return nil, err
		}
		c.dir = dir
	}
	return c, nil
}

func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.data = nil
	if c.dir != "" {
		return os.RemoveAll(c.dir)
	}
	return nil
}

// DropMemory releases the RAM copy while retaining the disk tier.
func (c *Cache) DropMemory() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = nil
	if c.dir == "" {
		c.generation = 0
	}
}

// Invalidate forces the next View to fetch a new snapshot.
func (c *Cache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clear()
}

func (c *Cache) clear() {
	c.data = nil
	c.generation = 0
	if c.dir != "" {
		_ = os.Remove(filepath.Join(c.dir, "snapshot.duckdb"))
	}
}

// Only the first reader refreshes a cold cache. Each callback gets its
// own file, so a concurrent update can evict the cache without disrupting it.
func (c *Cache) restore(ctx context.Context, d Database, obj *gcs.ObjectHandle, path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.bucket != d.Bucket || c.key != d.Key {
		c.clear()
	}
	if c.generation != 0 {
		if c.size > d.MaxBytes {
			return ErrTooLarge
		}
		if !time.Now().Before(c.expires) {
			attrs, err := obj.Attrs(ctx)
			if errors.Is(err, gcs.ErrObjectNotExist) {
				c.clear()
				return storage.ErrNotFound
			}
			if err != nil {
				return err
			}
			if attrs.Generation != c.generation {
				c.clear()
			}
			c.expires = time.Now().Add(c.options.TTL)
		}
		if c.generation != 0 {
			if c.data != nil {
				return os.WriteFile(path, c.data, 0600)
			}
			if err := copySnapshot(filepath.Join(c.dir, "snapshot.duckdb"), path, c.size); err == nil {
				c.promote(path, c.size)
				return nil
			}
			c.clear()
		}
	}
	generation, err := d.download(ctx, obj, path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	size := info.Size()
	c.promote(path, size)
	if c.dir != "" {
		err = copySnapshot(path, filepath.Join(c.dir, "snapshot.duckdb"), size)
	}
	if err != nil {
		c.clear()
		return nil // The downloaded snapshot is usable even if caching failed.
	}
	if c.data == nil && c.dir == "" {
		return nil
	}
	c.bucket, c.key = d.Bucket, d.Key
	c.generation, c.size = generation, size
	c.expires = time.Now().Add(c.options.TTL)
	return nil
}

func (c *Cache) promote(path string, size int64) {
	if size <= c.options.MemoryBytes {
		c.data, _ = os.ReadFile(path)
	}
}

func copySnapshot(src, dst string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, size))
	if n != size {
		err = errors.Join(err, io.ErrUnexpectedEOF)
	}
	return errors.Join(err, out.Close())
}
