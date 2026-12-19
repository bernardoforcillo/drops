package storage

import (
	"bytes"
	"context"
	"io"
	"sync"
)

type entry struct {
	data []byte
	typ  string
}

// Memory is a concurrency-safe store for small objects. Reads are snapshots.
type Memory struct {
	mu      sync.RWMutex
	objects map[string]entry
}

func (s *Memory) Put(ctx context.Context, key string, src io.Reader, opt Options) error {
	r, typ, err := Prepare(ctx, key, src, opt)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.objects == nil {
		s.objects = make(map[string]entry)
	}
	s.objects[key] = entry{data, typ}
	return nil
}

func (s *Memory) Get(ctx context.Context, key string) (Object, error) {
	if err := CheckKey(key); err != nil {
		return Object{}, err
	}
	if err := ctx.Err(); err != nil {
		return Object{}, err
	}
	s.mu.RLock()
	e, ok := s.objects[key]
	s.mu.RUnlock()
	if !ok {
		return Object{}, ErrNotFound
	}
	return Object{ReadCloser: io.NopCloser(bytes.NewReader(e.data)), ContentType: e.typ, Size: int64(len(e.data))}, nil
}

func (s *Memory) Delete(ctx context.Context, key string) error {
	if err := CheckKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}
