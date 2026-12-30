# Events and object storage

Run `go run ./examples/events` from the repository root. The [example](../examples/events/main.go)
writes a text report, queues its key and starts a subscriber using the Jobs
worker plugin. It uses no external services.

## Typed events

```go
type Uploaded struct { Key string `json:"key"` }

topic := events.Topic[Uploaded]("report.uploaded.v1")
var bus events.Bus
unsubscribe, err := topic.Subscribe(&bus, "preview",
    func(ctx context.Context, id string, value Uploaded) error {
        return preview(ctx, id, value.Key)
    })
if err != nil { return err }
defer unsubscribe()
message, err := topic.Publish(ctx, &bus, Uploaded{Key: "reports/today.txt"})
```

A topic associates a Go type with a wire name. Use the same type on both
ends. The JSON envelope has `id`, `topic`, `time` and `data`. If a delivery
fails, retry the same envelope with `bus.Publish(ctx, message)` to retain
the ID. A new call on the topic generates a fresh ID.

The zero-value bus takes a snapshot of named listeners, then calls them
synchronously in registration order. Each receives its own decoded value.
Concurrent publishers can call a listener concurrently. An error from one
listener does not stop the next. Errors are joined, and a topic without
listeners returns `events.ErrNoSubscriber`. Cancellation stops further
dispatch. Unsubscribe affects future snapshots.

### Delivery options

| Destination | Wiring | Recovery |
| --- | --- | --- |
| In process | `&events.Bus{}` | The publisher sees errors immediately |
| Jobs | `events.Queue{Jobs: q}` | Store-backed retries and dead letters |
| PostgreSQL outbox | `pgoutbox.Publisher{Outbox: ob, Tx: tx}` | Published only after commit |
| Cloudflare Queues | `cfqueue.Publisher{Queue: queue}` | Pass `cfqueue.Forward(&bus)` to Queue.Consume |
| Go Cloud | `gocloud.Publisher{Topic: brokerTopic}` | Call `gocloud.Receive(ctx, sub, &bus)` once per message |

Use the [Jobs guide](jobs.md) to choose PostgreSQL, SQLite, Redis or
memory for `q`. All processes consuming a particular queue should have
the same routing configuration.

```go
out := events.Queue{Jobs: q, MaxAttempts: 5}
worker := jobs.Worker{Queue: q, Concurrency: 4}
if err := events.Register(&worker, &bus); err != nil { return err }
if err := app.Use(worker.Plugin("events")); err != nil { return err }
```

Publish to `out` instead of the bus. A job deduplicates by event ID until
forgotten. To track the job, call `out.Enqueue(ctx, message)` to get its ID.
Use `OnResult` to capture dead letters and apply your retention policy.
Retries deliver to the entire bus, including listeners that already
succeeded. Deduplicate external effects by listener and event ID, or use
one queue per independent consumer. Parallel workers do not guarantee order.

### Transactional publication

Use a dedicated outbox table created with `pg.NewOutboxTable`. The
`events/pgoutbox` adapter uses the existing outbox worker.

```go
ob := pg.NewOutbox(db, "report_events")
err := db.InTx(ctx, func(tx *pg.DB) error {
    if err := saveReportRow(ctx, tx, key); err != nil { return err }
    _, err := topic.Publish(ctx, pgoutbox.Publisher{Outbox: ob, Tx: tx}, Uploaded{Key: key})
    return err
})
if err != nil { return err }
```

Run `pg.NewOutboxWorker(ob).OnEvent(pgoutbox.Forward(&bus)).Run(ctx)`
in a worker process. To forward to another transport, pass its Publisher
instead. On a shared outbox, route by `pgoutbox.Kind` before forwarding.

A database transaction cannot roll back an object upload. Upload to a
unique key first, commit the row and event together, and reconcile orphan
objects after failures. Send the object key in the message to keep sizes
small.

## Object storage

```go
files, err := storage.OpenFiles("./data/reports")
if err != nil { return err }
var store storage.Store = files
err = store.Put(ctx, "reports/today.txt", strings.NewReader("42 orders"),
    storage.Options{ContentType: "text/plain"})
if err != nil { return err }
obj, err := store.Get(ctx, "reports/today.txt")
if err != nil { return err }
defer obj.Close()
_, err = io.Copy(dst, obj)
return err
```

Keys are relative slash-separated names. Empty segments, dot segments,
backslashes and absolute paths are rejected. Set `Options.SHA256` to the
expected hexadecimal digest for verification while reading the source.
The caller owns the source and closes the object returned by Get. Check
`errors.Is(err, storage.ErrNotFound)` for a missing object. Delete is
idempotent. Objects expose size and content type.

| Store | Behavior |
| --- | --- |
| `&storage.Memory{}` | In-process snapshots, whole object in RAM |
| `storage.OpenFiles(dir)` | Private directory, hashed filenames, MIME header, temporary file followed by rename |
| `r2store.Store{Bucket: bucket}` | Existing Cloudflare R2 REST client, buffered, 300 MiB limit |
| `gocloud.Store{Bucket: bucket}` | Streaming through a caller-owned Go Cloud bucket |

Use a dedicated application-owned directory for Files. It stores a private
file format. Keep unrelated files and symlinks out of it. The rename has
the atomicity guarantees of the host filesystem. To test a custom adapter
run `storagetest.Check(t, store)` on an isolated store.

## Optional cloud module

[adapters/gocloud](../adapters/gocloud) is a separate Go 1.26 module.
The main module still targets Go 1.22 and has no external dependencies.
Install it with `go get github.com/bernardoforcillo/drops/adapters/gocloud@v0.10.0`.
From the checkout run `cd adapters/gocloud && go test ./...` to test the adapter.

Supply an already configured Go Cloud bucket (for example S3, a compatible
MinIO endpoint, Google Cloud Storage or Azure Blob) or a Pub/Sub driver.
Import the provider in your application and close its handles there.

For a shared [query result cache](caching.md#composing-a-cache-for-any-dialect),
pass `gocloud.Store{Bucket: bucket}` to `objectstore.New` with a dedicated
prefix. To store a DuckDB database in GCS, use [duckdbgcs](../adapters/gocloud/duckdbgcs/README.md)
with a Google Cloud Storage bucket handle. Its writes check the object
generation before replacing the snapshot.

`SignedURL(ctx, key, ttl)` requests a temporary GET link. A driver without
signing support can return `storage.ErrUnsupported`. Multipart behavior
depends on the chosen driver.

Receive acknowledges successful processing and requests redelivery on
failure if the driver supports Nack. Otherwise it returns the error with
the message unacknowledged. Stop consumption and follow the broker's
recovery policy. Configure delivery limits for malformed messages.
