package main

import (
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/bernardoforcillo/drops/adapters/gocloud/duckdbgcs"
	"google.golang.org/api/option"
)

// A single-object JSON API fixture exercises the real Go client and DuckDB.
type bucketFixture struct {
	mu         sync.Mutex
	data       []byte
	generation int
	downloads  int
}

func (b *bucketFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet {
		if b.generation == 0 {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"missing"}}`)
			return
		}
		if r.URL.Query().Get("alt") == "media" {
			b.downloads++
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("X-Goog-Generation", strconv.Itoa(b.generation))
			w.Header().Set("Content-Length", strconv.Itoa(len(b.data)))
			_, _ = w.Write(b.data)
			return
		}
	} else if r.Method == http.MethodPost {
		if r.URL.Query().Get("ifGenerationMatch") != strconv.Itoa(b.generation) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || params["boundary"] == "" {
			w.WriteHeader(400)
			return
		}
		parts := multipart.NewReader(r.Body, params["boundary"])
		metadata, err := parts.NextPart()
		if err != nil {
			w.WriteHeader(400)
			return
		}
		_ = metadata.Close()
		payload, err := parts.NextPart()
		if err != nil {
			w.WriteHeader(400)
			return
		}
		data, err := io.ReadAll(payload)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		b.data = data
		b.generation++
	} else {
		w.WriteHeader(405)
		return
	}
	fmt.Fprintf(w, `{"generation":"%d","size":"%d"}`, b.generation, len(b.data))
}

func TestService(t *testing.T) {
	fixture := &bucketFixture{}
	server := httptest.NewServer(fixture)
	defer server.Close()
	client, err := storage.NewClient(context.Background(), option.WithEndpoint(server.URL+"/storage/v1/"), option.WithoutAuthentication(), storage.WithJSONReads())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	snapshots, err := duckdbgcs.NewCache(duckdbgcs.CacheOptions{TTL: time.Hour, MemoryBytes: maxSnapshot, DiskDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshots.Close()
	handler := routes(duckdbgcs.Database{Bucket: client.Bucket("example"), Key: "db/events.duckdb", MaxBytes: maxSnapshot, Cache: snapshots})
	call := func(method, path, body string, status int, want string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		if response.Code != status || strings.TrimSpace(response.Body.String()) != want {
			t.Fatalf("%s %s: %d %q", method, path, response.Code, response.Body.String())
		}
	}
	call("GET", "/healthz", "", 204, "")
	call("GET", "/events/count", "", 200, `{"count":0}`)
	call("POST", "/events", `{"id":"a"}`, 204, "")
	call("GET", "/events/count", "", 200, `{"count":1}`)
	call("GET", "/events/count", "", 200, `{"count":1}`)
	snapshots.DropMemory()
	call("GET", "/events/count", "", 200, `{"count":1}`)
	fixture.mu.Lock()
	downloads := fixture.downloads
	fixture.mu.Unlock()
	if downloads != 1 {
		t.Fatalf("expected one snapshot download; got %d", downloads)
	}
	call("POST", "/events", `{"id":"a"}`, 204, "")
	call("POST", "/events", `{"id":"b"}`, 204, "")
	call("GET", "/events/count", "", 200, `{"count":2}`)
}
