// Package duckdbgcs runs Drops callbacks against a local DuckDB snapshot
// and conditionally publishes updates to Google Cloud Storage.
package duckdbgcs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	gcs "cloud.google.com/go/storage"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/stdlib"
	"github.com/bernardoforcillo/drops/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// ErrConflict signals that the object changed before the conditional upload.
	ErrConflict = errors.New("duckdbgcs: snapshot conflict")
	ErrTooLarge = errors.New("duckdbgcs: snapshot exceeds MaxBytes")
)

// Database uses a caller-owned bucket. Register the duckdb database/sql
// driver in the application. MaxBytes limits the database file, not query memory.
type Database struct {
	Bucket   *gcs.BucketHandle
	Key      string
	MaxBytes int64
	// Cache optionally caches View snapshots. Updates always read from GCS.
	Cache *Cache
}

// View opens the current snapshot read-only. Missing objects return storage.ErrNotFound.
func (d Database) View(ctx context.Context, fn func(*duckdb.DB) error) error {
	return d.run(ctx, false, fn)
}

// Update creates a missing database or replaces the generation it read.
// The callback runs once. Close all rows and finish transactions before returning.
func (d Database) Update(ctx context.Context, fn func(*duckdb.DB) error) error {
	return d.run(ctx, true, fn)
}

func (d Database) run(ctx context.Context, write bool, fn func(*duckdb.DB) error) (err error) {
	if d.Bucket == nil || d.MaxBytes <= 0 || fn == nil {
		return errors.New("duckdbgcs: bucket, positive MaxBytes and callback required")
	}
	if err := storage.CheckKey(d.Key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "drops-duckdb-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	path := filepath.Join(dir, "snapshot.duckdb")
	obj := d.Bucket.Object(d.Key)
	if !write && d.Cache != nil {
		if err := d.Cache.restore(ctx, d, obj, path); err != nil {
			return err
		}
		return useDatabase(ctx, path, false, fn)
	}
	generation, err := d.download(ctx, obj, path)
	if err != nil && !(write && errors.Is(err, storage.ErrNotFound)) {
		return err
	}
	if err := useDatabase(ctx, path, write, fn); err != nil || !write {
		return err
	}
	if _, err := os.Stat(path + ".wal"); err == nil {
		return errors.New("duckdbgcs: uncheckpointed WAL")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if d.Cache != nil {
		// Invalidate even on an ambiguous upload failure or a conflict.
		defer d.Cache.Invalidate()
	}
	return d.upload(ctx, obj, path, generation)
}

func useDatabase(ctx context.Context, path string, write bool, fn func(*duckdb.DB) error) (err error) {
	if !write {
		path += "?access_mode=read_only"
	}
	pool, err := sql.Open("duckdb", path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, pool.Close()) }()
	db := duckdb.New(stdlib.New(pool))
	if err := fn(db); err != nil {
		return err
	}
	if write {
		_, err = db.Exec(ctx, "CHECKPOINT")
		return err
	}
	return ctx.Err()
}

func (d Database) download(ctx context.Context, obj *gcs.ObjectHandle, path string) (int64, error) {
	r, err := obj.NewReader(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return 0, storage.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	defer r.Close()
	if r.Attrs.Generation <= 0 || r.Attrs.Size <= 0 {
		return 0, errors.New("duckdbgcs: invalid object metadata")
	}
	if r.Attrs.Size > d.MaxBytes {
		return 0, ErrTooLarge
	}
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, r.Attrs.Size+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return 0, err
	}
	if n != r.Attrs.Size {
		return 0, io.ErrUnexpectedEOF
	}
	return r.Attrs.Generation, nil
}

func (d Database) upload(ctx context.Context, obj *gcs.ObjectHandle, path string, generation int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() > d.MaxBytes {
		return ErrTooLarge
	}
	if info.Size() == 0 {
		return errors.New("duckdbgcs: empty database")
	}
	condition := gcs.Conditions{GenerationMatch: generation, DoesNotExist: generation == 0}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	w := obj.If(condition).NewWriter(run)
	w.ContentType = "application/octet-stream"
	if _, err := io.Copy(w, f); err != nil {
		cancel()
		_ = w.Close()
		return uploadError(err)
	}
	return uploadError(w.Close())
}

func uploadError(err error) error {
	var apiErr *googleapi.Error
	if (errors.As(err, &apiErr) && apiErr.Code == 412) || status.Code(err) == codes.FailedPrecondition {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return err
}
