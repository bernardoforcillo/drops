package duckdbgcs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func TestCache(t *testing.T) {
	for _, mode := range []string{"memory", "disk", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			var downloads, checks, version atomic.Int64
			version.Store(1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("alt") == "media" {
					downloads.Add(1)
					w.Header().Set("X-Goog-Generation", fmt.Sprint(version.Load()))
					fmt.Fprint(w, version.Load())
					return
				}
				checks.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"generation":"%d","size":"1"}`, version.Load())
			}))
			defer server.Close()
			client, err := gcs.NewClient(ctx, option.WithEndpoint(server.URL+"/storage/v1/"), option.WithoutAuthentication(), gcs.WithJSONReads())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			opts := CacheOptions{TTL: time.Minute, MemoryBytes: 1}
			if mode != "memory" {
				opts.DiskDir = t.TempDir()
			}
			if mode == "disk" {
				opts.MemoryBytes = 0
			}
			cache, err := NewCache(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			d := Database{Bucket: client.Bucket("example"), Key: "db", MaxBytes: 10, Cache: cache}
			dir := t.TempDir()
			read := func(index int) {
				path := filepath.Join(dir, fmt.Sprint(index))
				if err := cache.restore(ctx, d, d.Bucket.Object(d.Key), path); err != nil {
					t.Error(err)
					return
				}
				b, err := os.ReadFile(path)
				if err != nil || string(b) != fmt.Sprint(version.Load()) {
					t.Errorf("got %q, %v", b, err)
				}
			}
			var readers sync.WaitGroup
			for i := 0; i < 8; i++ {
				readers.Go(func() { read(i) })
			}
			readers.Wait()
			if downloads.Load() != 1 || checks.Load() != 0 {
				t.Fatal("cold reads should share one download")
			}
			if mode == "hybrid" {
				cache.DropMemory()
				read(11)
				if downloads.Load() != 1 || checks.Load() != 0 || string(cache.data) != "1" {
					t.Fatal("disk should refill memory without accessing GCS")
				}
			}
			cache.expires = time.Time{}
			read(8)
			if downloads.Load() != 1 || checks.Load() != 1 {
				t.Fatal("unchanged generation should reuse snapshot")
			}
			version.Store(2)
			cache.expires = time.Time{}
			read(9)
			if mode == "hybrid" && string(cache.data) != "2" {
				t.Fatal("stale memory after generation change")
			}
			cache.Invalidate()
			read(10)
			if downloads.Load() != 3 || checks.Load() != 2 {
				t.Fatal("expected refresh and invalidation")
			}
		})
	}
}
