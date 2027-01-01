# Caching, and knowing when to stop

## Composing a cache for any dialect

Use memory alone for the cheapest setup. Add disk with storage.OpenFiles
or a shared bucket through the Go Cloud adapter. Both implement storage.Store,
so objectstore.New can turn either into a cache. Nest tiered.New to add
more layers. A miss at every layer runs the query. A hit fills the nearer
layers. Construct the stack once per service and close it on shutdown.

```go
// Imports: drops/cache, drops/cache/memory, drops/cache/objectstore,
// drops/cache/tiered, drops/storage and time.
func resultsCache(dir string, shared storage.Store) (cache.Cache, error) {
    var lower cache.Cache
    if shared != nil {
        bucket, err := objectstore.New(shared, "cache/results-v1")
        if err != nil {
            return nil, err
        }
        lower = bucket
    }
    if dir != "" {
        files, err := storage.OpenFiles(dir)
        if err != nil {
            return nil, err
        }
        disk, err := objectstore.New(files, "results-v1")
        if err != nil {
            return nil, err
        }
        if lower == nil {
            lower = disk
        } else {
            lower = tiered.New(tiered.Options{L1: disk, L2: lower})
        }
    }
    ram := memory.New(memory.Options{MaxEntries: 256})
    if lower == nil {
        return ram, nil
    }
    return tiered.New(tiered.Options{L1: ram, L2: lower})
}
```

On every SQL dialect, pass the stack to engine.NewResultCache and add
[Cached](#any-select-on-any-dialect) to a SELECT. On PostgreSQL, SQLite
(including D1) and MySQL, entities take it with WithCache. For Qdrant, or
for a result that is not one SELECT, wrap the read with cache.LoadJSON.
Pass nil to disable caching. This example uses an entity query with a
JSON-compatible result.

```go
rows, err := cache.LoadJSON(ctx, stack, key, time.Hour, query.All)
```

For Qdrant use a callback that calls client.Search(ctx, collection, req).
Build keys from the database, tenant, access scope, query parameters
and result version. Include a data revision if writes can race with
reads. Otherwise delete affected keys after writes. A local hit can
remain visible on other instances until its TTL expires. Cache errors
are returned to the caller. LoadJSON requires JSON round trips to
preserve the result, including any numeric types.

For a [typed OLAP plan](../olap/README.md), cache the final groups.
The callback runs the join and aggregation on a miss.

```go
top, err := cache.LoadJSON(ctx, stack, key, time.Hour,
    func(ctx context.Context) ([]olap.Group[string, int64], error) {
        return plan.Run(ctx, sales)
    })
```

For revenue by country, include the orders revision, customer snapshot
ID, date range, tenant, access scope and ranking version in the key.
When either source changes, use a new key or delete the old one.
The TTL controls reuse of the result. The plan's spill files last
only for the execution that created them.

Object-store expiry is logical. Use a disposable directory with a size
limit and configure a lifecycle rule for the bucket prefix. Keep cached
results separate from the DuckDB database. Cloud Run's writable disk
uses RAM and disappears with the instance. For small results start
with RAM only. Add shared storage when repeated cold starts justify
the extra operations. The snapshot cache in duckdbgcs is independent.

## Any SELECT, on any dialect

Choose the cache at the point where you consume the result. The builder's
`Cached` methods cache materialized SQL results. `drops.All`, `drops.One`,
`drops.Each` and `olap.FromRows` use the builder's `Rows` cursor and run
the query each time. To reuse the final ranking across several sources,
wrap `plan.Run` in `cache.LoadJSON` as shown above. Its key is independent
of SQL topics. A backend error from `LoadJSON` reaches the caller.

The cache is part of the query engine, so PostgreSQL, MySQL, SQLite,
ClickHouse and DuckDB share one implementation:

```go
results := engine.NewResultCache(stack, time.Minute)

err := db.Select().From(Orders).Where(OrderCustomer.Eq(id)).
    Cached(results,
        engine.UnscopedTopic("orders"),
        engine.ValueTopic("orders", "customer_id", id)).
    All(ctx, &orders)

// After a write that did not go through an entity:
err = results.InvalidateTable(ctx, "orders")
```

- It covers `All`, `One` and, where the builder has it, `Count`. On
  DuckDB the methods are `Scan` and `ScanOne`.
- [Topics](#topics) are optional. Without any, a result depends on every
  table the statement reads, and a write to one of them drops it.
  `engine.TTLOnly()` turns that off and saves a lookup.
- The key is made from the statement the request sends, with its tenant
  and other filters in it. Two tenants never share an entry.
- Concurrent misses run one query, and every caller gets its own rows.
- In a transaction, or with `FOR UPDATE` and the like, the query always
  runs.
- A result that could not be stored without losing part of it is not
  stored: a field type with unexported state and no `MarshalBinary` is
  the usual case. The query then runs every time.
- Any `cache.Cache` works. The cached reads of every dialect are tested
  on real Redis and Memcached servers, in memory, tiered, and on disk.
- With `cache/tiered` and more than one process, set `L1TTL` to a few
  seconds. An invalidation clears the shared tier and the local one, not
  the local tier of other processes: they can serve the old result for
  `L1TTL`, and without one until the entry's own TTL.
- Workers KV propagates a write in about a minute, so topics are no
  faster than that there.
- The key does not know which database it ran on. When two databases
  share a backend, give each a `results.Namespace("name")`.

A cached result costs a key and a decode: about 30 µs for 50 rows from
memory, where an indexed PostgreSQL query on the same machine took 145 µs.
It pays off with slow queries and busy databases, not with fast lookups.

## Entities

A read-through cache on an entity is four lines:

```go
var Docs = pg.NewAutoEntity[Doc]("docs").
    WithCache(redis, 5*time.Minute)
```

`Get` serves from the cache and dedupes concurrent misses through a
single-flight group, so a thundering herd of "give me user 42"
resolves to one query. Every write through the entity that addresses a
row by key drops the entry. That part is easy, because a primary-key
entry has exactly one thing that can invalidate it.

In a transaction, reads skip the cache and nothing is stored. Entries are
dropped when the write runs and again when `InTx` commits, because
another request may have cached the old row in between. With `Begin` only
the first happens: repeat the invalidation after your `Commit`.

Query results are the hard part, and until recently drops was honest
about giving up on them:

> Query entries rely on TTL alone — invalidation across an arbitrary
> WHERE/JOIN topology is intractable in the general case, and TTL is
> usually the right trade for read-heavy services.

That is true of the general case. It is not true of the cases services
actually cache.

## Topics

A lookup by a foreign key, a list scoped to a tenant, a row by a
unique column: each has a shape narrow enough to say what a change
would have to touch to affect it. A **topic** is that shape.

A query declares the topics it read. A write announces the topics it
touched. An overlap evicts. The idea is
[InstantDB's](https://github.com/instantdb/instant), whose reactive
queries are kept correct by exactly this matching; it transfers to a
relational cache without the triple store underneath it.

```go
idx := pg.NewTopicIndex(redis, 24*time.Hour)

var Orders = pg.NewAutoEntity[Order]("orders").
    WithCache(redis, 5*time.Minute).
    WithTopics(idx, "customer_id", "tenant_id")
```

```go
rows, err := Orders.Query(db).
    Where(pg.Eq(OrderCustomer, custID)).
    DependsOn(
        pg.UnscopedTopic("orders"),
        pg.ValueTopic("orders", "customer_id", custID),
    ).
    All(ctx)
```

Now a change to customer 9's orders leaves customer 7's cached list
alone, and a change to customer 7's drops it immediately.

## The three shapes, and the one rule

There are three kinds of topic, and the difference between the first
two is the whole design.

| topic | touched by | declared by |
|---|---|---|
| `TableTopic("orders")` | **every** change to the table | queries with no filter |
| `UnscopedTopic("orders")` | only changes that cannot name their values | queries **with** a filter |
| `ValueTopic("orders", "customer_id", 7)` | changes where that column had or now has that value | queries filtered on it |

The rule, in one sentence: **a query must depend on a topic that every
change able to alter its result will touch.**

An unfiltered query — a `COUNT`, a full list, anything a row *anywhere*
in the table can change — declares `TableTopic`. A filtered query
declares `UnscopedTopic` *instead of* `TableTopic`, plus its
`ValueTopic`s. That substitution is what keeps an ordinary row change
from evicting every query on the table.

Getting it wrong has two very different outcomes, and it is worth
naming both:

- A filtered query that declares `TableTopic` is **correct but
  pointless** — it is evicted by everything, exactly as before.
- An unfiltered query that declares `UnscopedTopic` is **silently
  wrong** — a row change will not evict it and it will serve a stale
  count.

When in doubt, `TableTopic` is always correct and never precise.

## How it works, and what that costs

There is no reverse index from topic to cache key. Maintaining one
over a plain `Get`/`Set`/`Delete` backend cannot be done without
races, and the cache interface is deliberately that small.

Instead every topic has a **generation** — an opaque random value in
the same cache — and a query's key embeds the generations of the
topics it declared. Invalidating a topic deletes its generation; the
next reader mints a fresh one; every key that embedded the old one
becomes unreachable.

The consequences, stated plainly:

- **Immediate for correctness.** A stale entry is never served after
  its topic is invalidated, because nothing computes its key any more.
- **Not immediate for memory.** The unreachable entries occupy the
  backend until their own TTL expires. Query entries need a TTL for
  that reason, and this is the one real cost of the scheme.
- **One extra round trip per query**, batched into a single `GetMulti`
  when the backend implements `cache.MultiCache` — which
  `cache/redis`, `cache/memcached` and `cache/memory` all do.
- **Generations must outlive query entries.** A generation that
  expires first only causes misses, never wrong answers, but it causes
  them for every query on the table at once. Give the index a long TTL,
  or zero for none.

If the backend cannot answer, the query is **not** served from cache
and falls through to the database. Serving from a key whose freshness
cannot be established is the one outcome worse than not caching.

## What a query depends on when it declares nothing

On every table it reads: joined, in a subquery, or in hand-written SQL.
drops takes the names from the statement's text. That is always safe and
never precise, so declare topics where writes to a busy table evict too
much.

Three things it cannot see:

- **What a view or a database function reads.** Declare the topics of the
  tables underneath.
- **Table functions, files, comments and backslashes in a string.** The
  result then lives for the TTL, and its events carry
  `engine.ReasonTopicsUnknown`.
- **Writes that announce nothing.** Entities with `WithCache` announce
  theirs. Anything else
  [owes the cache a call](#anything-that-bypasses-the-entity-layer-owes-the-cache-a-call).

## Seeing what the cache does

```go
results.Stats()["orders"] // {Hits:950 Misses:40 Shared:10 Skipped:0 Failed:0}

results.Observe(func(ctx context.Context, e engine.CacheEvent) {
    cacheEvents.WithLabelValues(e.Table, e.Outcome.String()).Inc()
})
```

A cache that fails does not fail the query, so this is the only place it
shows. `Failed` on a write means that an entry may be stale until its
TTL. `Skipped` means that the result cannot be cached, and `Reason` says
why. On an entity, `Orders.Cache()` has the same two methods.

## Writes are precise in one direction only

Of the entity write paths, only `Create` can name exactly what it
touched:

```go
// Create → InvalidateRow(nil, after) — precise.
// Update / Save / Delete / Patch / bulk writes → InvalidateTable — the whole table.
```

For a bulk insert it is the cost of naming every row. For the others: **drops does not read a
row before writing it**, so it knows what the row became and not what
it was. An update that moves an order from customer 7 to customer 9
changes the answer to both "orders of 7" and "orders of 9", and an
invalidation built from the new value alone would leave customer 7's
cached list holding a row that has left it. Reading the old row first
would make every write two round trips to buy precision most callers
do not need.

So those writes are correct and blunt. Two ways to get the precision
back where it matters.

**Call it yourself, with the before-image you already have:**

```go
err := idx.InvalidateRow(ctx, "orders", before, after, "customer_id")
```

`InvalidateRow` touches the value topic on *both* sides of the change,
which is the part that is easy to get wrong by hand.

**Or drive invalidation from the change stream instead.** A
[logical replication](cdc.md) consumer is handed both images by the
server, so it can be exact without any extra read:

```go
err := pg.Reassemble(ctx, stream, func(ctx context.Context, tx pg.Transaction) error {
    for _, ch := range tx.Changes {
        if err := idx.InvalidateRow(ctx, ch.Table, ch.Old, ch.New, "customer_id"); err != nil {
            return err
        }
    }
    return nil
})
```

This is how InstantDB does it, and the reason its invalidation is
precise where a write-path hook cannot be. It needs
[`REPLICA IDENTITY FULL`](cdc.md#declaring-what-to-replicate) on the
tables whose old values you are scoping by — the default identity
carries the key and nothing else, so `ch.Old` would have no
`customer_id` in it.

A column absent from a row map is **skipped rather than treated as
NULL**: a change feed that reports only the columns it has must not be
read as asserting the others were empty.

## Invalidation from PostgreSQL

Use [logical replication](cdc.md#invalidate-a-shared-result-cache)
to pick up committed writes from other services, scripts and raw SQL.
Include every relevant table in the publication and in
`mirror.LogicalOptions.Tables`. Use a shared backend directly for
result entries and topic generations. A process-local L1 can keep
an old generation until its own TTL expires.

The sink covers SELECTs with inferred table dependencies and scoped
queries that include `engine.UnscopedTopic(table)`. It does not expire
primary-key entries from `Entity.Get`, `engine.TTLOnly()` results or
arbitrary `cache.LoadJSON` keys. Declare the base tables of views and
functions explicitly. Invalidate manually after a migration or
`TRUNCATE`, which the row stream does not cover.

## Anything that bypasses the entity layer owes the cache a call

Without a replication consumer, a raw `db.Exec` or bulk `UPDATE` needs
an explicit invalidation after commit:

```go
_, err := db.Exec(ctx, `UPDATE orders SET status = 'archived' WHERE created_at < $1`, cutoff)
_ = idx.InvalidateTable(ctx, "orders")   // owed
```

`InvalidateTable` touches `TableTopic` and `UnscopedTopic` together,
which between them reach every query on the table however it was
scoped. It is the call to make when in doubt.

## When not to use this

- **A cache with a short TTL and a cheap query.** The extra round trip
  per read may cost more than the misses it prevents.
- **A query whose topics you cannot state confidently.** A wrong
  declaration in the unsafe direction serves stale data. Leave
  `DependsOn` off and keep the TTL: that is the behaviour drops had
  before, and it is still a defensible one.
- **Aggregates over a whole table under heavy write load.** They
  declare `TableTopic`, so they are evicted by every row change, and
  the cache never warms. A materialised view refreshed on a schedule
  is the better tool.

## In-process eviction

With a positive `MaxEntries`, `cache/memory` evicts in insertion order.
Reads and overwrites of live keys keep their place. Each live key has a
linked list node so deletion can unlink it directly. With no limit the
cache skips the queue entirely. Set `SweepEvery` to reclaim expired keys
even when nobody reads them, and call `Close` to stop the janitor.

A sweep scans the map once under the write lock. For large caches, measure
the pause with a representative key count. Run the local microbenchmarks
with `go test ./cache/memory -run '^$' -bench 'Benchmark(Sweep|Churn)$' -benchmem`.
Sweep excludes setup. Churn measures a set and delete with 9,999 other keys.
