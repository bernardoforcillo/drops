# drops documentation

drops is a SQL toolkit for Go with no dependencies. It gives you typed
schema declarations, a query builder that checks your comparisons at
compile time, and entity CRUD — across PostgreSQL, MySQL, SQLite,
ClickHouse and Qdrant, and on Cloudflare D1, Vectorize, Workers AI,
Workers KV, R2 and Queues.

## Upgrading to 0.10.1

See the [changelog](../changelog.md#0101---2026-12-30) for the full list.
Existing code needs no changes. The `pgxdriver` module now streams
PostgreSQL logical replication and adds one dependency,
`github.com/jackc/pglogrepl`. The core module still has none.

```sh
go get github.com/bernardoforcillo/drops@v0.10.1
```

Install only the optional modules your application imports.

| Module | Minimum Go | Install |
|---|---|---|
| [Native PostgreSQL](getting-started.md) | 1.25 | `go get github.com/bernardoforcillo/drops/pgxdriver@v0.10.1` |
| [Go Cloud](events-storage.md) | 1.26 | `go get github.com/bernardoforcillo/drops/adapters/gocloud@v0.10.1` |
| [Iceberg](../adapters/iceberg/README.md) | 1.26.3 | `go get github.com/bernardoforcillo/drops/adapters/iceberg@v0.10.1` |

To mirror tables from the write-ahead log, see [streaming](cdc.md#streaming).

A reseed can now walk a text or uuid key. Its cursor lives in a new
`lastKey` column of the backfill state table. Add it to an existing
table before the first such reseed:

```sql
ALTER TABLE "backfillJobs" ADD COLUMN "lastKey" text;
```

## Upgrading to 0.10.0

See the [changelog](../changelog.md#0100---2026-12-30) for the full list.
The core module still requires Go 1.22 and has no external dependencies.
Existing code needs no changes.

```sh
go get github.com/bernardoforcillo/drops@v0.10.0
```

Install only the optional modules your application imports.

| Module | Minimum Go | Install |
|---|---|---|
| [Native PostgreSQL](getting-started.md) | 1.25 | `go get github.com/bernardoforcillo/drops/pgxdriver@v0.10.0` |
| [Go Cloud](events-storage.md) | 1.26 | `go get github.com/bernardoforcillo/drops/adapters/gocloud@v0.10.0` |
| [Iceberg](../adapters/iceberg/README.md) | 1.26.3 | `go get github.com/bernardoforcillo/drops/adapters/iceberg@v0.10.0` |

To aggregate and join query results in Go, see the [OLAP guide](../olap/README.md).

## Upgrading to 0.9.0

For [query results](caching.md#composing-a-cache-for-any-dialect), wrap
reads with `cache.LoadJSON` and choose a cache backend. Include the tenant,
access scope and query parameters in the key. Delete affected keys after
writes or use a versioned key.

For [DuckDB on GCS](../adapters/gocloud/duckdbgcs/README.md), install
both the core and Go Cloud modules above. The [Cloud Run example](../examples/duckdb-cloud-run/README.md)
shows how to cache the database file for one hour and publish updates
with a generation check.

## Upgrading to 0.8.0

For upgrades from earlier versions, see the [0.8.0 changelog](../changelog.md#080---2026-12-19).
Existing `InTx` calls keep their defaults. For [transaction options and
savepoints](operations.md#transaction-options-and-savepoints), upgrade
the PostgreSQL adapter alongside the core if you use pgx. Use the
[cache guide](caching.md#in-process-eviction) to tune expiry sweeps.
For existing [mirror reseeds](mirror.md), choose a new job name if a
previous run skipped keys at or below zero.

## Start here

| | |
|---|---|
| [Getting started](getting-started.md) | Install, connect, first query, first entity. Twenty minutes. |
| [Declaring a schema](schema.md) | Tables, columns, types — and how to keep the schema and the struct from drifting apart. |
| [Entities and CRUD](entities.md) | Get / Create / Update / Delete, composite keys, relations, pagination. |
| [The `drops` CLI](cli.md) | generate, migrate, push, drift, pull, baseline, status — and how a CLI reads a Go schema. |

## By topic

| | |
|---|---|
| [Plugins and background jobs](jobs.md) | Component lifecycle, typed workers, SQL and Redis queues, retries and cron. |
| [Events and object storage](events-storage.md) | Typed delivery, transactional outbox, files and optional cloud adapters. |
| [Choosing a dialect](dialects.md) | What each of the six backends gives you, and what it does not. Read this before porting a schema. |
| [Running on Cloudflare](cloudflare.md) | D1, Vectorize, Workers AI, Workers KV, R2, Queues and Hyperdrive — which of them is a database, what each one takes away, and the session that makes read replication safe. |
| [Vector search](vector-search.md) | One query vocabulary over pgvector, ClickHouse and Qdrant. |
| [OLAP in Go](../olap/README.md) | Join typed streams, rank groups, choose a memory budget and measure disk spill. |
| [Iceberg scans](../adapters/iceberg/README.md) | Read a snapshot, project Arrow columns and join them with SQL rows. |
| [Shared SQL engine](dialects.md#the-shared-engine) | Keyset pagination, per-parent limits and dialect capabilities. |
| [OLTP → OLAP → vector](mirror.md) | Keeping one table mirrored across all three, without three schema declarations. |
| [Change data capture](cdc.md) | Reading the write-ahead log instead of asking every writer to write twice — and the slot that fills your disk if you look away. |
| [Tenancy](tenancy.md) | The predicate that cannot be forgotten: where it is declared, which clause it lands in, and the four things the test suite enforces about it. |
| [Caching](caching.md) | Compose result caches across dialects and invalidate entity queries by topic. |
| [DuckDB on Cloud Run](../examples/duckdb-cloud-run/README.md) | Deploy a private service with a GCS snapshot and local RAM and disk caches. |
| [Query plans](plans.md) | Measuring how selective a predicate is, hinting the planner, and holding the plan to a test. |
| [Running it](operations.md) | The SQLSTATEs that mean "do something else", draining a node for failover, durable jobs, results that will not fit in memory, and which driver you have to connect through for COPY and LISTEN to answer. |
| [Testing](testing.md) | The two suites, why the second exists, and which of your tests belongs in which. |
| [`drops lint`](lint.md) | Three query mistakes caught at build time, and the false-positive story for each. |

## Reference

Package documentation lives with the code, at
[pkg.go.dev/github.com/bernardoforcillo/drops](https://pkg.go.dev/github.com/bernardoforcillo/drops).
Every package has runnable examples; `go doc` works offline.

The [readme](../readme.md) is the tour — what exists, in one page. These
documents are the explanation.

## A note on what is not here

drops is pre-1.0 and the surface is not evenly deep. PostgreSQL has the
most (migrations, outbox, saga, event store, audit, tenancy, geo,
money); SQLite has most of it; MySQL has the schema and query surface,
relations, entity caching and the tenancy scope layer, but not audit or authz;
ClickHouse is analytical
rather than transactional; Qdrant is a focused HTTP client, not SQL at
all. The Cloudflare backends are drivers and adapters rather than
dialects of their own — D1 runs the SQLite dialect, and
[cloudflare.md](cloudflare.md) is the page for what it cannot do.
[dialects.md](dialects.md) has the table. Where a page describes
something one dialect cannot do, it says so rather than leaving you to
find out.
