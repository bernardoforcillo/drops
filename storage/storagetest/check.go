// Package storagetest checks storage adapters against the portable contract.
package storagetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/storage"
)

// Check writes and deletes a test key. Use a disposable store.
func Check(t *testing.T, s storage.Store) {
	t.Helper()
	ctx := context.Background()
	const key = "reports/a b.txt"
	const data = "hello, world"
	opts := storage.Options{ContentType: "text/plain", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	put := func(value string, opt storage.Options) error { return s.Put(ctx, key, strings.NewReader(value), opt) }
	if err := put(data, opts); err != nil {
		t.Fatal(err)
	}
	if err := put("wrong", opts); !errors.Is(err, storage.ErrChecksum) {
		t.Fatalf("checksum: %v", err)
	}
	failed := errors.New("source failure")
	if err := s.Put(ctx, key, io.MultiReader(strings.NewReader("partial"), badReader{failed}), storage.Options{}); !errors.Is(err, failed) {
		t.Fatalf("source: %v", err)
	}
	read := func(want string) {
		t.Helper()
		obj, err := s.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(obj)
		closeErr := obj.Close()
		if err != nil || closeErr != nil || string(body) != want || obj.Size != int64(len(want)) || obj.ContentType != "text/plain" {
			t.Fatalf("got %q (%d %q), %v %v", body, obj.Size, obj.ContentType, err, closeErr)
		}
	}
	read(data)
	if err := put("", storage.Options{ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	read("")
	for i := 0; i < 2; i++ {
		if err := s.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Get(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	for _, bad := range []string{"", ".", "../x", "/a", "a//b", "a\\b", "a/./b", "a\x00b"} {
		if err := s.Put(ctx, bad, strings.NewReader(data), opts); !errors.Is(err, storage.ErrKey) {
			t.Fatalf("key %q: %v", bad, err)
		}
		if _, err := s.Get(ctx, bad); !errors.Is(err, storage.ErrKey) {
			t.Fatalf("read key %q: %v", bad, err)
		}
		if err := s.Delete(ctx, bad); !errors.Is(err, storage.ErrKey) {
			t.Fatalf("delete key %q: %v", bad, err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Put(canceled, key, strings.NewReader(data), opts); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type badReader struct{ err error }

func (b badReader) Read([]byte) (int, error) { return 0, b.err }
