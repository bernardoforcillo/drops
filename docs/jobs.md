# Plugins and background jobs

Run `go run ./examples/jobs` for a complete in-memory worker that starts,
processes a typed report and joins on shutdown. Both packages use only
the Go standard library and Drops. A database driver or Redis client
belongs to the application.

## Choose a queue

Use [pg.JobQueue](../pg/jobs.go) for PostgreSQL jobs that expose progress,
operator cancellation and explicit heartbeats. The portable `jobs` package
has a different table and protocol. It runs typed handlers, retries and
scheduled deliveries. The two queues do not consume each other's records.

| Store | Setup | Durability |
| --- | --- | --- |
| `&jobs.Memory{}` | Share one pointer in the process | Lost on exit |
| `jobs.SQL` | PostgreSQL or SQLite, run `Ensure` before starting workers | Database transactions |
| `jobs.Redis` | Supply an EVAL callback and a dedicated prefix | Depends on Redis persistence and eviction settings |

For SQL, pass a Drops driver. A PostgreSQL or SQLite Drops DB exposes
`db.Driver()`. The schema uses a shared `drops_jobs` table with a polling
index. Provision it once with a migration or call `Ensure` at startup.

```go
store := jobs.SQL{Driver: db.Driver(), Queue: "reports"}
if err := store.Ensure(ctx); err != nil {
    return err
}
q := jobs.Queue{Store: store}
```

To enqueue atomically with a business write, copy the store and set
its Driver to the same `drops.Tx` before calling Enqueue. Use a pool for
workers. For SQLite configure a busy timeout, and share one connection
when testing with a private in-memory database.

For Redis, a go-redis client can supply the callback directly via a closure.

```go
store := jobs.Redis{
    Prefix: "{drops-reports}",
    Eval: func(ctx context.Context, script string, keys []string, args ...any) (string, error) {
        return client.Eval(ctx, script, keys, args...).Text()
    },
}
q := jobs.Queue{Store: store}
```

Keep all keys in one hash slot. Configure persistence and a no-eviction
policy for durable work. Keep this namespace separate from disposable cache
entries. The adapter needs hashes, sorted sets and Lua scripting.

## Submit work and run handlers

A producer can run independently. Use a different queue for each worker
group. All consumers of one queue should understand every kind on it.

```go
type Report struct{ Project string }
id, err := q.Enqueue(ctx, "report", Report{"drops"}, jobs.Options{
    Key: "drops-week-23", Priority: 5, MaxAttempts: 4,
    At: time.Now().Add(time.Minute),
})
```

Keep the returned ID. A key deduplicates submissions of the same kind
within a queue, including completed and failed jobs until forgotten.
The first payload wins. Without a key each submission gets a random ID.

```go
w := jobs.Worker{Queue: q, Concurrency: 4, Lease: time.Minute,
    OnError: func(err error) { log.Print(err) },
    OnResult: func(j jobs.Job) { log.Print(j.ID, " ", j.State) },
}
if err := jobs.Register(&w, "report", buildReport); err != nil {
    return err
}
return w.Run(ctx)
```

The signature of `buildReport` is `func(context.Context, string, Report) error`.
The string is the job ID. Use it to deduplicate external effects. For a
single poll, call `w.Step(ctx)`. Callbacks run synchronously on worker
goroutines and should be quick, concurrency-safe and free of panics.

## Lifecycle and cron

For a long-lived application, use the worker plugin instead of calling
Run directly. This example starts a worker and a weekday scheduler.

```go
daily, err := q.Cron("daily", "0 9 * * 1-5", "report", Report{"drops"})
if err != nil { return err }
var app plugin.App
if err := app.Use(w.Plugin("reports")); err != nil { return err }
if err := app.Use(daily.Plugin(w.OnError, "reports")); err != nil { return err }
if err := app.Start(ctx); err != nil { return err }
<-ctx.Done()
shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
defer cancel()
return app.Stop(shutdown)
```

Start validates names and dependencies before invoking any hooks. A
failed startup stops previously started components in reverse order.
Each failed component must clean up its own partial startup. Define a
`plugin.Plugin{Name: ..., Requires: ..., Start: ..., Check: ..., Stop: ...}`
for your own components, or use `plugin.Background` for a blocking loop.
Call `app.Check(ctx)` from readiness probes. Always call Stop explicitly.
Handlers must honor cancellation. A stop timeout leaves unfinished work
to the handler and lease recovery.

Cron uses UTC minutes, numeric five-field syntax, Sunday 0, lists,
ranges and steps. When both day fields are restricted, either can match.
Each active replica submits the same key per schedule, kind and minute.
Keep the record through that minute. A restart does not replay missed
minutes. Use `Tick(ctx, at)` to submit a specific scheduled minute manually.

## Delivery and recovery

* Workers prioritize 9 over 0, then earliest due time and ID. Polling
  defaults to 250 ms. Heavy high-priority traffic can starve other work.
* Each claim consumes an attempt. Workers renew every third of the lease.
  An expired lease can be claimed again. Revision checks reject stale
  completions. A process can crash after an external side effect, so
  duplicate delivery is possible. Keep machine clocks synchronized.
* Handler errors, decoding failures and panics retry after 1, 2, 4 seconds
  and so on, capped at 1024 seconds. Override this with `Worker.Backoff`.
  The default budget is three attempts. An exhausted job stays in
  `jobs.Dead`. Monitor `OnResult` and retain failed IDs for inspection.
* Read `q.Store.Load(ctx, id)` for state, attempt count and last error.
  Use `q.Retry(ctx, id)` to replay a dead letter. Terminal records retain
  payload and error text. Set an application retention policy and call
  `q.Forget(ctx, id)` once deduplication and inspection are no longer needed.
* To add another backend, implement `jobs.Store` and run
  `jobstest.Check(t, store)` against a disposable, empty queue. The test
  includes eight concurrent writers racing on a single revision.
