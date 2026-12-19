package storage_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/bernardoforcillo/drops/storage"
	"github.com/bernardoforcillo/drops/storage/storagetest"
)

func TestMemory(t *testing.T) { storagetest.Check(t, &storage.Memory{}) }

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	s, err := storage.OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	storagetest.Check(t, s)
	ctx := context.Background()
	for _, k := range []string{"a", "a/b"} {
		if err := s.Put(ctx, k, strings.NewReader(k), storage.Options{}); err != nil {
			t.Fatal(err)
		}
	}
	other, err := storage.OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "a/b"} {
		obj, err := other.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(obj)
		obj.Close()
		if err != nil || string(data) != k || obj.ContentType != "application/octet-stream" {
			t.Fatal(string(data), err)
		}
	}
}
