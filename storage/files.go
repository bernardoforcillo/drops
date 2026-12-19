package storage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Files uses a private directory. Each object is a single file containing
// a length-prefixed MIME type and the payload. Names are hashes of keys
// so "a" and "a/b" can coexist and keys never become filesystem paths.
type Files struct{ root string }

func OpenFiles(dir string) (*Files, error) {
	if dir == "" {
		return nil, errors.New("storage: directory required")
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	return &Files{root}, nil
}

func (s *Files) path(key string) string {
	return filepath.Join(s.root, fmt.Sprintf("%x.obj", sha256.Sum256([]byte(key))))
}

func (s *Files) Put(ctx context.Context, key string, src io.Reader, opt Options) error {
	r, typ, err := Prepare(ctx, key, src, opt)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.root, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	var header [2]byte
	binary.BigEndian.PutUint16(header[:], uint16(len(typ)))
	_, err = f.Write(header[:])
	if err == nil {
		_, err = f.WriteString(typ)
	}
	if err == nil {
		_, err = io.Copy(f, r)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path(key))
}

func (s *Files) Get(ctx context.Context, key string) (Object, error) {
	if err := CheckKey(key); err != nil {
		return Object{}, err
	}
	if err := ctx.Err(); err != nil {
		return Object{}, err
	}
	f, err := os.Open(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, err
	}
	obj, err := readObject(f)
	if err != nil {
		f.Close()
	}
	return obj, err
}

func readObject(f *os.File) (Object, error) {
	info, err := f.Stat()
	if err != nil {
		return Object{}, err
	}
	var header [2]byte
	if _, err = io.ReadFull(f, header[:]); err != nil {
		return Object{}, err
	}
	n := binary.BigEndian.Uint16(header[:])
	if n == 0 || n > 4096 {
		return Object{}, errors.New("storage: invalid file header")
	}
	typ := make([]byte, n)
	if _, err = io.ReadFull(f, typ); err != nil {
		return Object{}, err
	}
	return Object{ReadCloser: f, ContentType: string(typ), Size: info.Size() - 2 - int64(n)}, nil
}

func (s *Files) Delete(ctx context.Context, key string) error {
	if err := CheckKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := os.Remove(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
