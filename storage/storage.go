// Package storage provides portable object reads, writes and deletes.
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"mime"
	"strings"
	"time"
)

var (
	ErrNotFound    = errors.New("storage: object not found")
	ErrKey         = errors.New("storage: invalid key")
	ErrChecksum    = errors.New("storage: SHA-256 mismatch")
	ErrUnsupported = errors.New("storage: unsupported operation")
)

// Store treats keys as slash-separated names. Delete is idempotent.
// Callers own the input reader and must close each returned Object.
type Store interface {
	Put(context.Context, string, io.Reader, Options) error
	Get(context.Context, string) (Object, error)
	Delete(context.Context, string) error
}

// Signer is an optional capability for time-limited downloads.
type Signer interface {
	SignedURL(context.Context, string, time.Duration) (string, error)
}

// Options controls a write. SHA256 is an optional expected hex digest.
type Options struct {
	ContentType string
	SHA256      string
}

type Object struct {
	io.ReadCloser
	ContentType string
	Size        int64
}

// CheckKey enforces the same key syntax across adapters.
func CheckKey(key string) error {
	if !fs.ValidPath(key) || key == "." || strings.ContainsAny(key, "\\\x00\r\n") {
		return ErrKey
	}
	return nil
}

// Prepare validates a write and returns a context-aware reader. Adapters
// must read it through EOF and abort on any failure before committing.
func Prepare(ctx context.Context, key string, src io.Reader, opt Options) (io.Reader, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err := CheckKey(key); err != nil {
		return nil, "", err
	}
	if src == nil {
		return nil, "", errors.New("storage: nil reader")
	}
	typ := opt.ContentType
	if typ == "" {
		typ = "application/octet-stream"
	}
	if _, _, err := mime.ParseMediaType(typ); err != nil || len(typ) > 4096 || strings.ContainsAny(typ, "\r\n") {
		return nil, "", errors.New("storage: invalid content type")
	}
	r := &reader{ctx: ctx, src: src, want: opt.SHA256}
	if opt.SHA256 != "" {
		if raw, err := hex.DecodeString(opt.SHA256); err != nil || len(raw) != sha256.Size {
			return nil, "", ErrChecksum
		}
		r.hash = sha256.New()
	}
	return r, typ, nil
}

type reader struct {
	ctx  context.Context
	src  io.Reader
	hash hash.Hash
	want string
}

func (r *reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p)
	if r.hash != nil {
		r.hash.Write(p[:n])
		if err == io.EOF && !strings.EqualFold(hex.EncodeToString(r.hash.Sum(nil)), r.want) {
			return n, ErrChecksum
		}
	}
	if e := r.ctx.Err(); e != nil {
		return n, e
	}
	return n, err
}
