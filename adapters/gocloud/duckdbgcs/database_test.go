package duckdbgcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	gcs "cloud.google.com/go/storage"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/storage"
	"google.golang.org/api/option"
)

func TestSnapshot(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Query().Get("alt") != "media" {
				t.Errorf("expected media download")
			}
			w.Header().Set("X-Goog-Generation", "42")
			fmt.Fprint(w, "data")
			return
		}
		switch r.URL.Query().Get("ifGenerationMatch") {
		case "0":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"generation":"42","size":"4"}`)
		case "42":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPreconditionFailed)
			fmt.Fprint(w, `{"error":{"code":412,"message":"stale generation"}}`)
		default:
			t.Errorf("missing generation condition: %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := gcs.NewClient(ctx, option.WithEndpoint(server.URL+"/storage/v1/"), option.WithoutAuthentication(), gcs.WithJSONReads())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	d := Database{Bucket: client.Bucket("example"), Key: "db/test.duckdb", MaxBytes: 4}
	obj := d.Bucket.Object(d.Key)
	path := filepath.Join(t.TempDir(), "local.duckdb")
	generation, err := d.download(ctx, obj, path)
	if err != nil || generation != 42 {
		t.Fatalf("download: %d %v", generation, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "data" {
		t.Fatalf("snapshot: %q %v", data, err)
	}
	if err := d.upload(ctx, obj, path, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.upload(ctx, obj, path, generation); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	d.MaxBytes = 3
	if _, err := d.download(ctx, obj, path); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	if err := d.upload(ctx, obj, path, 0); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	d.Key = "../invalid"
	if err := d.View(ctx, func(*duckdb.DB) error { return nil }); !errors.Is(err, storage.ErrKey) {
		t.Fatal(err)
	}
}
