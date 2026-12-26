// The service owns one cache for its lifetime. Each request uses a private
// DuckDB file; only successful updates publish a new generation to GCS.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/storage"
	"github.com/bernardoforcillo/drops/adapters/gocloud/duckdbgcs"
	"github.com/bernardoforcillo/drops/duckdb"
	dropsstorage "github.com/bernardoforcillo/drops/storage"
	_ "github.com/duckdb/duckdb-go/v2"
)

const maxSnapshot = 100 << 20

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	bucket := os.Getenv("BUCKET")
	if bucket == "" {
		return errors.New("BUCKET is required")
	}
	key := os.Getenv("DB_KEY")
	if key == "" {
		key = "db/events.duckdb"
	}
	if err := dropsstorage.CheckKey(key); err != nil {
		return err
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, err := storage.NewClient(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	snapshots, err := duckdbgcs.NewCache(duckdbgcs.CacheOptions{
		TTL: time.Hour, MemoryBytes: maxSnapshot, DiskDir: os.TempDir(),
	})
	if err != nil {
		return err
	}
	defer snapshots.Close()
	db := duckdbgcs.Database{Bucket: client.Bucket(bucket), Key: key, MaxBytes: maxSnapshot, Cache: snapshots}
	server := &http.Server{Addr: ":" + port, Handler: routes(db), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 55 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

type event struct {
	ID string `json:"id"`
}

func routes(db duckdbgcs.Database) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		var input event
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil || input.ID == "" || len(input.ID) > 128 || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "expected one JSON object with an id of 1–128 bytes", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		err := db.Update(ctx, func(local *duckdb.DB) error {
			if _, err := local.Exec(ctx, "CREATE TABLE IF NOT EXISTS events (id VARCHAR PRIMARY KEY)"); err != nil {
				return err
			}
			_, err := local.Exec(ctx, "INSERT INTO events VALUES ($1) ON CONFLICT DO NOTHING", input.ID)
			return err
		})
		if err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /events/count", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		var count int64
		err := db.View(ctx, func(local *duckdb.DB) error {
			rows, err := local.Query(ctx, "SELECT count(*) FROM events")
			if err != nil {
				return err
			}
			defer rows.Close()
			if !rows.Next() {
				return errors.New("missing count row")
			}
			return rows.Scan(&count)
		})
		if err != nil && !errors.Is(err, dropsstorage.ErrNotFound) {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]int64{"count": count})
	})
	return mux
}

func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, duckdbgcs.ErrConflict):
		http.Error(w, "retry with the same event id", http.StatusConflict)
	case errors.Is(err, duckdbgcs.ErrTooLarge):
		http.Error(w, "snapshot exceeds the configured limit", http.StatusInsufficientStorage)
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "database timeout", http.StatusGatewayTimeout)
	default:
		log.Printf("database operation: %v", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
	}
}
