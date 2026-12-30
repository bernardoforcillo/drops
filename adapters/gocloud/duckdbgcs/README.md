# DuckDB snapshots on Google Cloud Storage

Use this adapter for small databases with occasional writes. Each call
works on a private temporary file. `View` opens a read-only copy from
the [optional cache](#optional-snapshot-cache) or GCS. It returns
`storage.ErrNotFound` for a missing object. `Update` reads from GCS or
creates a new database when the object is missing. It checkpoints and
closes DuckDB before publishing a conditional replacement.

## Cloud Run

Create a regional Standard bucket in the service region. Grant the Cloud
Run service account object read, create and delete permissions on the
bucket (for example roles/storage.objectUser). The Google client uses
Application Default Credentials. Reuse the client between requests.

Start with concurrency 1, minimum instances 0 and a single writer.
Cloud Run's writable filesystem uses instance memory. Budget for the
database, WAL, temporary query files, DuckDB and upload buffers. MaxBytes
checks the snapshot size before download and before upload. It does not
limit memory use during the callback.

## Go example

Install both modules with Go 1.26 or newer.

```sh
go get github.com/bernardoforcillo/drops@v0.10.1 github.com/bernardoforcillo/drops/adapters/gocloud@v0.10.1
go get github.com/duckdb/duckdb-go/v2@v2.20001.0
```

Register the DuckDB driver in your application and build for the target
Linux architecture. The example uses a 100 MiB snapshot limit.

```go
package example

import (
    "context"

    "cloud.google.com/go/storage"
    "github.com/bernardoforcillo/drops/adapters/gocloud/duckdbgcs"
    "github.com/bernardoforcillo/drops/duckdb"
    _ "github.com/duckdb/duckdb-go/v2"
)

func Open(ctx context.Context, bucket string) (duckdbgcs.Database, func() error, error) {
    client, err := storage.NewClient(ctx)
    if err != nil {
        return duckdbgcs.Database{}, nil, err
    }
    db := duckdbgcs.Database{
        Bucket: client.Bucket(bucket),
        Key: "db/events.duckdb",
        MaxBytes: 100 << 20,
    }
    return db, client.Close, nil
}

func Add(ctx context.Context, db duckdbgcs.Database, id int64) error {
    return db.Update(ctx, func(local *duckdb.DB) error {
        if _, err := local.Exec(ctx, "CREATE TABLE IF NOT EXISTS events (id BIGINT PRIMARY KEY)"); err != nil {
            return err
        }
        _, err := local.Exec(ctx, "INSERT INTO events VALUES ($1) ON CONFLICT DO NOTHING", id)
        return err
    })
}

func Count(ctx context.Context, db duckdbgcs.Database) (int64, error) {
    var count int64
    err := db.View(ctx, func(local *duckdb.DB) error {
        rows, err := local.Query(ctx, "SELECT count(*) FROM events")
        if err != nil {
            return err
        }
        defer rows.Close()
        if rows.Next() {
            return rows.Scan(&count)
        }
        return rows.Err()
    })
    return count, err
}
```

Keep all queries and transactions inside the callback. A callback error
discards local changes. Events in other systems are outside the snapshot
transaction. An update creates the object only if absent or replaces the
exact generation it read. On errors.Is(err, duckdbgcs.ErrConflict), read
the latest state and retry only if safe. A timeout during upload can
leave the outcome uncertain. Use stable IDs to make retries idempotent.
For frequent writes, batch changes into one Update.

## Optional snapshot cache

Create one cache per database at service startup. Reuse it across requests.
The example below uses both tiers. Import time and os.

```go
cache, err := duckdbgcs.NewCache(duckdbgcs.CacheOptions{
    TTL: time.Hour,
    MemoryBytes: 100 << 20,
    DiskDir: os.TempDir(),
})
if err != nil {
    return err
}
defer cache.Close() // At service shutdown.
db.Cache = cache
```

View looks in RAM, then on disk, then in GCS. A disk hit refills RAM
when the snapshot fits. Set MemoryBytes to zero for disk only, leave
DiskDir empty for memory only, or leave db.Cache nil to disable caching.
Each View still gets a private temporary file. Cloud Run counts both
temporary files and its local disk cache against instance memory.

Before TTL expires, a cache hit makes no GCS request. The next View
checks object metadata and fetches the file only if the generation
changed. Other instances can see an earlier snapshot for up to the TTL.
Update always reads GCS and invalidates both tiers after the upload
attempt. DropMemory releases only the RAM copy. Invalidate clears both.
The disk cache is local to the service process and removed on Close.
