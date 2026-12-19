// Package r2store adapts a Cloudflare R2 REST bucket to storage.Store.
package r2store

import (
	"context"
	"errors"
	"io"

	"github.com/bernardoforcillo/drops/cloudflare"
	"github.com/bernardoforcillo/drops/cloudflare/r2"
	"github.com/bernardoforcillo/drops/storage"
)

// Store buffers objects up to the R2 REST limit. Use an S3-compatible
// streaming adapter for larger objects.
type Store struct{ Bucket *r2.Bucket }

func (s Store) Put(ctx context.Context, key string, src io.Reader, opt storage.Options) error {
	r, typ, err := storage.Prepare(ctx, key, src, opt)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(r, r2.MaxObjectSize+1))
	if err != nil {
		return err
	}
	if len(b) > r2.MaxObjectSize {
		return r2.ErrObjectTooLarge
	}
	_, err = s.Bucket.Put(ctx, key, b, r2.PutOptions{ContentType: typ})
	return err
}

func (s Store) Get(ctx context.Context, key string) (storage.Object, error) {
	if err := storage.CheckKey(key); err != nil {
		return storage.Object{}, err
	}
	obj, err := s.Bucket.Get(ctx, key)
	if errors.Is(err, cloudflare.ErrNotFound) {
		return storage.Object{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.Object{}, err
	}
	return storage.Object{ReadCloser: obj.Body, ContentType: obj.ContentType, Size: obj.Size}, nil
}

func (s Store) Delete(ctx context.Context, key string) error {
	if err := storage.CheckKey(key); err != nil {
		return err
	}
	err := s.Bucket.Delete(ctx, key)
	if errors.Is(err, cloudflare.ErrNotFound) {
		return nil
	}
	return err
}
