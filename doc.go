// Package drops is a Drizzle-inspired, driver-agnostic SQL toolkit for Go.
//
// The root package defines the [Driver], [Tx], [Rows] and [Result] interfaces
// that adapt the toolkit to any underlying database connection (database/sql,
// pgx, or your own pool) plus the building blocks for composing SQL:
// [Expression] and [Builder].
//
// [SQL] is the escape hatch for the operator the DSL does not model:
// it mixes literal SQL text with column references and with values that
// [Arg] binds as parameters, so leaving the builder no longer means
// leaving parameterisation with it.
//
// [FieldError] is the shape a constraint violation takes once a dialect
// has translated it back into the struct field the database refused —
// the answer to "the email is taken" that cannot be established in
// application code without a race.
//
// [All], [One] and [Each] scan a [RowSource] into a type chosen at the
// call site. Use [All] for a slice, [One] for the first row and [Each]
// to visit rows as they arrive. A SELECT builder or an Iceberg scan can
// supply the cursor. Each closes it when the visitor returns an error.
//
// [github.com/bernardoforcillo/drops/olap] joins and aggregates typed
// streams in Go. Use FromRows for a RowSource and FromSlice for Go
// values. A plan can share a memory budget across joins and aggregation
// and spill to temporary files.
//
// [github.com/bernardoforcillo/drops/engine] provides shared SQL
// generation and result caching. SelectBuilder.Cached applies to the
// builder's materializing methods. The Rows cursor executes the query.
//
// [Multi] is a transaction written down as a value: an ordered list of
// named steps run inside one transaction. When a step fails, the
// [MultiError] says which one, why, and what had already succeeded —
// the three things a bare closure passed to [InTx] cannot tell you.
// Being a value, it can also be enumerated before it runs, which is
// something a test can assert about a transaction script.
//
// Observability is provided by [Hook], [ChainHooks], and [CallHook] — a
// single contract shared by every dialect. A ready-made structured hook
// is available via [LoggerHook].
//
// [WithQueryTags] attaches application context — controller, action,
// request id — to every statement as a trailing SQLCommenter comment,
// which is what lets a slow entry in pg_stat_statements be traced back
// to the code that issued it. It is plumbed into the statement path
// rather than built on [Hook], because a hook fires after the
// operation and cannot change what was sent.
//
// [Hook] and the rest of the observability surface answer what ran.
// What is running *now* — and how to stop it — is a different
// question, and one a hook cannot answer because it fires after the
// operation: see [github.com/bernardoforcillo/drops/pg.StatementRegistry].
//
// # Dialect packages
//
//   - [github.com/bernardoforcillo/drops/pg] — PostgreSQL. Full surface:
//     SELECT / INSERT / UPDATE / DELETE, DDL (schemas, enums, sequences,
//     views, functions, triggers, indexes), file-based migrations, and
//     eager-loaded relations (HasMany, HasOne, BelongsTo, ManyToMany,
//     MorphTo, MorphMany). Includes opt-in ORM features: lifecycle
//     hooks (OnInsert / OnUpdate / OnDelete), default scopes, typed
//     Entity[T] with validators and optimistic locking. Beyond the
//     builders: change data capture from the write-ahead log, a query
//     cache invalidated by topic rather than by TTL, pg_hint_plan
//     directives and assertions on the resulting plan, an in-flight
//     statement registry for failover and shutdown, a durable job
//     queue, and Count-Min sketches for selectivity.
//
//   - [github.com/bernardoforcillo/drops/clickhouse] — ClickHouse. Typed
//     columns (Array, Nullable, LowCardinality, Decimal, DateTime64, Tuple,
//     Map, Enum8/16), full SELECT (PREWHERE, FINAL, SAMPLE, ASOF JOIN,
//     SETTINGS), batch INSERT, and the analytics-aggregate library.
//
//   - [github.com/bernardoforcillo/drops/duckdb] — DuckDB. In-process
//     analytics, nested types, schema inspection and transactional DDL.
//
//   - [github.com/bernardoforcillo/drops/mysql] — MySQL and MariaDB.
//     Typed queries, entities, relation loading and migrations.
//
//   - [github.com/bernardoforcillo/drops/sqlite] — SQLite and Cloudflare D1.
//     Typed queries, entities, relations and schema changes.
//
//   - [github.com/bernardoforcillo/drops/qdrant] — Qdrant vector database.
//     Stdlib-only HTTP client: collection management, upsert/delete/retrieve,
//     search / recommend / scroll, and a Must/Should/MustNot filter DSL.
//
// # Cloudflare
//
// Seven products, seven different relationships to this library. Only
// one of them is a database drops speaks to; the shared API client is
// [github.com/bernardoforcillo/drops/cloudflare].
//
//   - [github.com/bernardoforcillo/drops/cloudflare/d1] — Cloudflare
//     D1 as a [Driver], so the SQLite dialect runs on it unchanged.
//     Two transports: the public REST API, and a Worker of yours
//     holding the binding, for which the package ships the wire
//     protocol, a reference handler and a conformance suite. D1 has
//     no interactive transactions, so [InTx] there buffers writes
//     and ships them as one batch — read the package comment before
//     relying on it. Its Session type carries D1's read-replication
//     bookmark, which is what stops a replica's read from going
//     backwards; its Admin type provisions databases, reads and
//     restores Time Travel bookmarks, and moves SQL dumps in and out.
//
//   - [github.com/bernardoforcillo/drops/cloudflare/vectorize] —
//     Vectorize as a
//     [github.com/bernardoforcillo/drops/vector.Store]. Its filter
//     language is conjunctive, so the operators it lacks are refused
//     rather than approximated. Its Admin type creates the index,
//     whose dimension and metric cannot be changed afterwards.
//
//   - [github.com/bernardoforcillo/drops/cloudflare/workersai] — the
//     embeddings that fill it. An
//     [github.com/bernardoforcillo/drops/mirror.Embedder] has always
//     been a function the caller supplies, because drops cannot guess
//     how a row becomes a vector; this is Cloudflare's answer, on the
//     same token as the index.
//
//   - [github.com/bernardoforcillo/drops/cloudflare/r2] — R2 object
//     storage, for the operations that produce a file rather than a
//     row: the D1 export that has to outlive Time Travel's thirty
//     days, a schema dump kept beside a migration.
//
//   - [github.com/bernardoforcillo/drops/cloudflare/queues] —
//     Cloudflare Queues, the durable hop an outbox publishes to, with
//     the pull consumer that is the only kind reachable from Go.
//     [github.com/bernardoforcillo/drops/mirror.QueuesSink] puts the
//     change stream on one.
//
//   - [github.com/bernardoforcillo/drops/cloudflare/hyperdrive] — not
//     a backend but a pooler in front of your own PostgreSQL, and the
//     list of drops features that stop working behind one. Several
//     fail silently, which is what the list is for. It also creates
//     the configuration a Worker binds, because the pooler has to
//     exist before anything can point at it.
//
// # Cache packages
//
//   - [github.com/bernardoforcillo/drops/cache] — driver-agnostic cache
//     interface (Get / Set / Delete / Exists / TTL / Ping / Close) plus a
//     MultiCache batch extension and sentinel errors.
//
//   - [github.com/bernardoforcillo/drops/cache/memory] — in-process FIFO
//     cache with TTL and an optional janitor goroutine. Zero deps; ideal
//     for tests and the local tier of a two-level cache.
//
//   - [github.com/bernardoforcillo/drops/cache/redis] — Redis backend with
//     a minimal RESP2 client and a bounded connection pool. Zero deps.
//
//   - [github.com/bernardoforcillo/drops/cache/memcached] — Memcached.
//
//   - [github.com/bernardoforcillo/drops/cache/objectstore] — file or bucket
//     storage for cached results.
//
//   - [github.com/bernardoforcillo/drops/cache/tiered] — compose two caches
//     and promote hits from the lower tier.
//
//   - [github.com/bernardoforcillo/drops/cache/cloudflarekv] — Cloudflare
//     Workers KV. Eventually consistent, with a sixty-second floor on
//     a TTL, so it suits something expensive to compute and safe to
//     serve stale rather than a cache a write must invalidate.
//
// # Adapter
//
//   - [github.com/bernardoforcillo/drops/stdlib] — wraps a *sql.DB as a
//     drops.Driver so any database/sql driver works with drops out of the box.
//
// # Code generation
//
//   - [github.com/bernardoforcillo/drops/cmd/dropsgen] — optional
//     binary that emits zero-reflection bind/scan helpers from
//     `//drops:entity`-annotated structs. Pair with `go:generate` to
//     skip reflection on the hot row-binding path.
package drops
