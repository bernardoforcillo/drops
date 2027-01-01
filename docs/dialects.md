# Choosing a dialect

drops targets six backends. They are not interchangeable, and the
honest summary is that PostgreSQL is where the library is deepest.

Cloudflare D1 is not a sixth: it is SQLite, reached over HTTP, so it
runs the SQLite dialect and appears in the SQLite column of the table
below. What it takes away is a service limit rather than a dialect
difference, and [cloudflare.md](cloudflare.md) is the page for it.

| | PostgreSQL | SQLite | MySQL | ClickHouse | DuckDB | Qdrant |
|---|---|---|---|---|---|---|
| Schema, DDL, indexes | ✅ | ✅ | ✅ | ✅ | ✅ | n/a |
| Query builders | ✅ | ✅ | ✅ | ✅ | ✅ | n/a |
| Entity CRUD | ✅ | ✅ | ✅ | ✅ | ✅ | n/a |
| Drift check | ✅ | ✅ | ✅ | ✅ | ✅ | n/a |
| Composite keys | ✅ | ✅ | ✅ | n/a | ✅ | n/a |
| Relations, eager loading | ✅ | partial | partial | — | — | — |
| Keyset pagination | ✅ | ✅ | ✅ | ✅ (via mirror) | — | ✅ (via vector) |
| Migrations, diff, snapshot | ✅ | ✅ | ✅ | diff + push² | diff + push³ | — |
| Introspection reads back | most¹ | ✅ | ✅ | most² | ✅ | — |
| Outbox, saga, event store | ✅ | ✅ | ✅ | event store | — | — |
| Typed driver errors, retry | ✅ | sentinels only | ✅ | — | — | — |
| Audit, tenancy, authz | ✅ | ✅ | ✅ | — | — | — |
| Entity cache (`WithCache`) | ✅ | ✅ | ✅ | — | — | — |
| [Cached SELECT](caching.md#any-select-on-any-dialect) (`Cached`) | ✅ | ✅ | ✅ | ✅ | ✅ | — |
| [Result cache](caching.md#composing-a-cache-for-any-dialect) (`cache.LoadJSON`) | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| [OLAP in Go](../olap/README.md) | `FromRows` | `FromRows` | `FromRows` | `FromRows` | `FromRows` | `FromSlice` |
| Vector search | ✅ pgvector | — | — | ✅ built-in | — | ✅ native |

Use `olap.FromRows[T](query)` with a SELECT builder or an
[Iceberg scan](../adapters/iceberg/README.md). For Qdrant, pass the
returned hits to `olap.FromSlice(hits)` to aggregate that result set.
The search limit still determines which hits reach the plan.

³ DuckDB has `Introspect`, `BuildSnapshot`, `Diff`, `Push` and
`CheckDrift`, but no file-based migrations, and its `Diff` returns a
plan with refusals: DuckDB's `ALTER TABLE` cannot touch a constraint.
See [DuckDB](#duckdb) below.

² ClickHouse has `Introspect`, `BuildSnapshot`, `Diff` and `Push` but
no migration generator, and its `Diff` returns a plan rather than a
list of statements — a great deal of what a ClickHouse schema change
would mean has no `ALTER` behind it and comes back as a refusal. Column
TTLs are the one declared thing `system.columns` cannot report, so they
are left out of the comparison and reported as a notice.

¹ PostgreSQL introspection reads back the schema-level objects as well
as the tables: enum types with their labels in catalogue order,
standalone sequences, views and materialised views, and per table
whether row-level security is enabled and forced together with its
policies. A schema declaring any of them reaches a steady state —
`TestPGPushIsIdempotentWithSchemaObjects` is what holds that.

What `Push` still cannot see is narrower and mostly about indexes: an
index's operator class, `WITH` storage parameters, column ordering or
`NULLS NOT DISTINCT`; an index with an expression element such as
`lower(name)`, which is reported as an `unrepresentable-index` notice
rather than compared; a multi-column foreign key; where a live sequence
has got to; which columns a view reads; and an enum label that was
removed or reordered, which PostgreSQL itself cannot do in place. The
authoritative list is "What Push cannot see" in `pg.Push`'s doc
comment, which is kept beside the behaviour rather than here.

Where a cell is empty the feature is not there yet, not disabled. The
package doc for each dialect says what it covers, and `## What's not
here` in the readme says what none of them do.

## PostgreSQL

The reference implementation. Everything else is measured against it.
Beyond the basics it has the production patterns most services end up
writing by hand: transactional outbox, saga, event sourcing,
idempotency keys, change feeds, logical-replication lag tracking,
sharding, materialised views, online DDL, query-plan capture, PostGIS
helpers, money and PII types.

Use it unless you have a reason not to.

Four of those — bulk `CopyFrom`, `Subscribe` and the LISTEN/NOTIFY
change feed, pool metrics, and connection acquisition — are optional
driver interfaces rather than SQL, and `database/sql` cannot express
any of them. Connect through `drops/pgxdriver` instead of
`drops/stdlib` and they answer; see [Which driver you connect
with](operations.md#which-driver-you-connect-with).

## SQLite

Close behind, and the right choice for tests, embedded use and small
deployments. Nearly all of pg's entity surface is there.

Differences that matter: types are affinities rather than declarations,
so a `Varchar(255)` is a `TEXT` and the length is not enforced.
`ALTER TABLE` cannot add a constraint, so constraints are declared
inline at create time. There is no zoned timestamp — store UTC.

Because `ALTER TABLE` cannot do most things, a migration that changes a
column, drops one, or changes a constraint becomes a **table rebuild**:
create the new shape, copy the rows, `DROP TABLE`, rename. `DROP TABLE`
takes every index and every trigger on the table with it, so
`Introspect` reads them out of `sqlite_master` and the rebuild replays
them after the rename. Three cases behave differently, deliberately:

- An index keyed on a column the rebuild removes is **dropped with the
  column**, the way PostgreSQL drops a dependent index, and the
  migration carries a comment saying so. `AnalyzeMigration` reports it
  as `rebuild-drops-index`.
- An index that reaches a removed column some other way — a partial
  index's `WHERE`, an expression key — is replayed as stored, because
  `PRAGMA index_info` does not report what those name. SQLite rejects
  the `CREATE INDEX` and the migration **fails and rolls back**, rather
  than losing an index drops could not reason about.
- A trigger is always replayed verbatim. SQLite does not resolve the
  names in a trigger body until it fires, so one naming a removed
  column is accepted here and fails later; drops warns instead
  (`rebuild-stale-trigger`).

The schema DSL cannot declare an index, so `Diff` and `Push` never
create or drop one on their own — an index you made by hand survives a
push untouched. For the same reason `DetectDrift` cannot see one: an
index added to production by hand is not reported as an unauthorised
change, because every index in every database would be.

**That replay only happens on the paths that read the database.**
`Push` and `DetectDrift` diff against a live `Introspect`, so they have
the stored DDL to put back. `GenerateMigration` diffs two snapshot
files, and a snapshot file records no index and no trigger — there is
nothing in the schema DSL for `BuildSnapshot` to record. A generated
migration that rebuilds a table therefore destroys its indexes and
triggers, and reading the database at generation time would not help:
the file is applied later, to servers the generator never saw, each
with its own indexes. So the generated SQL carries a comment above
every rebuild saying exactly that, `AnalyzeMigration` reports it as
`rebuild-loses-indexes`, and re-creating them is the reviewer's job.

### `sqlite.Push` refuses a destructive change (breaking change)

A rebuild is also where SQLite's destructive changes hide, and until
now `Push` had no guard against them at all. Pushing a schema with a
column removed applied cleanly, the rebuild copied the columns both
sides named, the data was gone and `err` was `nil`.

The reason it went unnoticed is worth stating, because it shapes the
fix. On PostgreSQL, `drops push` reads the plan it is about to run and
refuses the destructive statements in it — `DROP COLUMN`, `DROP TABLE`,
`TRUNCATE`. On SQLite there is no such statement to find. The plan is a
`CREATE`, an `INSERT … SELECT`, a `DROP TABLE` and a `RENAME`, and
those four are identical whether the rebuild widens the table or empties
half of it; the column that is going is simply absent from the
`INSERT`'s column list. **No guard that reads the SQL can see this.**
The fact lives in the diff — this column is in the previous snapshot
and not in the next one — so that is where it is computed, and it is
carried out to the caller rather than recovered afterwards.

`sqlite.Push` now returns `*sqlite.DestructiveChangeError` and applies
nothing when the change would destroy any of:

| Rule | What it is |
|---|---|
| `drop-column` | the column is in the database and not in the schema |
| `alter-column-type` | the column moves from `TEXT` affinity to a numeric one, and the copy converts as it goes: `'007'` arrives as `7` |
| `alter-column-set-not-null` | the column gains `NOT NULL` and rows still hold `NULL`, which the copy will not accept |
| `add-unique-constraint` | the column or column list gains `UNIQUE` and the rows already hold a value twice |
| `add-check-constraint` | the table gains a `CHECK` and a row already breaks it |
| `rebuild-drops-index` | the rebuild drops an index keyed on a departing column and does not put it back |
| `rebuild-stale-trigger` | the rebuild puts a trigger back naming a departing column; SQLite accepts it and it fails when it fires |

Three of them — `alter-column-set-not-null`, `add-unique-constraint`
and `add-check-constraint`, the tightenings — cost no data at all:
SQLite refuses the copy and the whole transaction rolls back. They are
in the list because without them the push dies partway through a
rebuild on a constraint message, which is the thing this guard exists
to turn into a readable refusal.

The names are `drops/pg`'s names wherever the meaning is the same, so
`drop-column` means here what it means there. The last two are what
`GenerateMigration` has always warned about through `AnalyzeMigration`
and `Push`, which prints no migration for anyone to read, did not.

There is one more rule, `drop-table`, and `Push` never reaches it. It
diffs only over the tables the schema declares — a table drops was
never told about belongs to somebody else — so deleting a `NewTable`
from the schema does not drop the table and does not raise a finding
either; it is left alone, silently, exactly as before. The rule is for
callers of `sqlite.DestructiveChanges` (below), which diffs whatever
two snapshots it is handed. Dropping a table still means writing the
`DROP` into a migration.

`PushOptions.AllowDestructive` applies them anyway — the same
permission `drops push --allow-destructive` carries on PostgreSQL, and
the same meaning: not that the change is safe, but that somebody has
read what it destroys. It does **not** answer a rename question, and a
rename answer does not permit a drop; a column being renamed rather
than dropped is a question about what the change means, and the two
must not collapse into one option. `sqlite.DestructiveChanges(prev,
cur, opts)` computes the same list from any pair of snapshots.

Two things deliberately do not trigger it. A rebuild that only widens a
table loses nothing and is not refused — otherwise the option would be
needed on almost every push and would stop meaning anything. And the
three tightenings are put to the rows before they are reported:
tightening a column that holds no `NULL`, declaring one unique that has
held distinct values all along, or adding a `CHECK` every row satisfies
all go through untouched.

The probe reads the table as the rebuild's `INSERT … SELECT` will
present it, not as it stands: a column this push renames is supplied
under its new name and one it adds under its default. SQLite reads a
double-quoted identifier matching no column as a string literal rather
than failing, so a probe against the raw table would ask a different
question and answer it confidently — which for a `CHECK` means a
silent acquittal and a push that then dies on that very constraint.

`PushOptions.DryRun` does not refuse. It returns the plan with
`PushResult.Destructive` filled in, because a preview that will not show
you what you would have to permit is no preview.

**This is a breaking change** for anyone who relied on the old silence:
a push that used to drop a column now stops. The migration path is one
option, or one flag.

One rebuild is impossible rather than lossy. `ALTER TABLE t_new RENAME
TO t` resolves every view and every trigger body that names `t`, and
between the `DROP` and the `RENAME` there is no `t` — so a table
referenced by a view, or by a trigger on another table, cannot be
rebuilt at all: the rename fails and the migration rolls back. Drop the
dependent object, rebuild, and re-create it.

## MySQL / MariaDB

The schema and query surface, entity CRUD with the drift check and
composite keys, migrations against `information_schema`, a
transactional outbox and event store, keyset pagination, typed driver
errors and the expression library. Relations are declared with
`NewRelations` and eager-loaded with `Find().With(...)`, one batched
query per edge — single-level, as in SQLite. The audit trail, the saga
coordinator, the entity cache, the authorisation guard, soft delete and
`DetectDrift` are all here.

Statement hooks (`OnInsert` / `OnUpdate` / `OnDelete`), mixins and
templates, the N+1 detector, `Explain`, tracing, test factories and
seeding, backfill, `Money` and PII redaction are all here too — MySQL
has everything SQLite has except the pieces it does not need. `Cast`,
`Enum` and `JSONPath` exist under those names already, written for
MySQL's own syntax; SQLite's `tenantguard` is a trigger workaround for
having no users or grants, and MySQL's answer to the same question is
`tenantview.go`, which covers writes as well.

What remains PostgreSQL-only is PostgreSQL-shaped: RLS, `LISTEN`,
`COPY`, logical replication, pgvector, PostGIS, materialised views,
sharding, plan hints.

Four differences shape the API rather than the SQL:

- **No transactional DDL, so migrations are recorded in two phases.**
  MySQL commits the open transaction when it meets DDL, so the
  transaction PostgreSQL and SQLite wrap a migration in does not exist
  here. `Migrator` writes the history row *before* the migration and
  marks it applied *after*, so one that fails leaves a row with a null
  `appliedAt`. The next `Up` refuses with `ErrMigrationInterrupted`
  rather than retrying (which would fail on a column that already
  exists) or skipping (which would call a half-applied migration done).
  A hook still gets a transaction of its own, which is why a data
  change belongs in one and not in the migration body.

- **No `RETURNING`.** `Entity.Create` issues the INSERT and reads the
  generated key back through the driver's `LastInsertId`. `CreateMany`
  deliberately does not backfill keys, because `LastInsertId` reports
  only the first row's and inferring the rest assumes a contiguous
  block `innodb_autoinc_lock_mode=2` does not guarantee.
- **Upsert keys on any unique index.** `ON DUPLICATE KEY UPDATE` has no
  conflict target, so it fires on a unique email as readily as on the
  primary key. Broader than PostgreSQL's `ON CONFLICT (id)`, and
  occasionally a surprise.
- **An aliased DELETE is written the long way.** MariaDB answers 1064
  to ``DELETE FROM t AS a``, so ``db.Delete(users.As("u"))`` emits the
  multi-table form, ``DELETE `u` FROM `users` AS `u` ``, which both
  families accept. That form takes no `ORDER BY` and no `LIMIT`, so a
  batched delete goes through the un-aliased handle; `Exec` returns
  `ErrAliasedDeleteBounded` rather than posting a statement the server
  is certain to reject.
- **No transactional DDL.** MySQL commits implicitly on every DDL
  statement, so a migration that fails half-way leaves the schema half
  changed — there is nothing to roll back to. That is the contract
  rather than a surprise: `Push` reports how far it got, and a single
  `ALTER TABLE` carrying several actions is atomic even though the
  migration around it is not.

### What a dropped column takes with it

A migration that drops a column and something naming it has one working
order — the dependent goes first — and getting there is not a port of
PostgreSQL's rule, because MySQL answers a different way for each kind.
Read off MariaDB 10.11: a secondary index over the dropped column alone
is **removed with the column**, so a `DROP INDEX` afterwards is 1091;
one over several columns is **narrowed** to the columns that remain and
stays, so the drop is not stale and is the only thing that gets rid of
it. A `UNIQUE` key over the column alone goes with it, but MariaDB will
not narrow a multi-column one and refuses the column drop with 1072. A
`CHECK` naming only that column goes with it on MariaDB and is refused
on MySQL 8.0.16+ with 3959; one naming a surviving column too is
refused on both with 1054. Either side of a foreign key — the column
the key is on, the column it points at, and the index it needs —
refuses with 1553. A single-column `PRIMARY KEY` goes with its column;
a composite one refuses with 1072.

`Diff` emits the foreign-key drops first, across every table, then the
indexes, `CHECK`s and primary keys on each, and only then the columns.
One hazard is not an ordering problem and remains: `DROP PRIMARY KEY`
on a table whose key covers an `AUTO_INCREMENT` column is 1075 wherever
it is put.

`Push` reaches the drop of an index the Go schema never declared only
under `PushOptions.DropUnmanagedIndexes`; under the default it withholds
it as an `unmanaged-index` notice, because it cannot tell an index the
schema stopped declaring from one somebody made by hand. The one
exception is an index keying a column the same push drops, which MySQL
will not leave as it is whatever Push does — so withholding the drop
there preserves nothing: it leaves a narrowed index nobody asked for, or
stops the push on 1072 or 1553. That drop goes through by default, under
a notice naming the index and the departing column.

Smaller things worth knowing before you port a schema: `TEXT` cannot be
indexed without a prefix length (`Index.Prefix`), so a column you mean
to index wants `Varchar`; `Timestamp(name, false)` maps to
`DATETIME(6)` rather than `TIMESTAMP`, because `TIMESTAMP` silently
converts through the session time zone; index names are scoped to their
table, so `DropIndex` takes one.

`Dialect.SupportsReturning()` reports false even on MariaDB 10.5+,
which has `RETURNING` for INSERT and DELETE but not UPDATE. drops
targets the intersection rather than emitting a clause the server may
reject.

## ClickHouse

Analytical, not transactional. Engine-bound tables across the MergeTree
family, CH-specific types (`Array`, `Nullable`, `LowCardinality`,
`Decimal`, `DateTime64`, `Tuple`, `Map`, `Enum`), the full SELECT
surface (`PREWHERE`, `FINAL`, `SAMPLE`, `ASOF JOIN`, `SETTINGS`), batch
INSERT, materialised views, and the analytics aggregates.

There is no `UPDATE`/`DELETE` in the usual sense — mutations rewrite
whole parts asynchronously — so the shape of a ClickHouse workload is
append, and collapse on merge. [mirror.md](mirror.md) is built on that.

**What runs out here is bytes, not parameters.** The other three
dialects refuse a statement carrying more bound parameters than the
backend accepts. ClickHouse has no such number: clickhouse-go binds `?`
by substitution, rendering each argument into the SQL text, so nothing
travels as a parameter. The ceiling is `max_query_size` — 262144 bytes
by default — on the text after substitution, and a batch of eight short
columns crosses it at about a thousand rows. Over it, the server answers
with a *syntax error* at a position where nothing is wrong. drops
estimates the substituted size from below and refuses first; the
estimate can only undershoot, so it never refuses a statement the server
would have taken.

`Introspect` reads a table back out of `system.tables` and
`system.columns`, `BuildSnapshot` derives the same shape from the Go
declaration, `Diff` puts them side by side and `Push` applies the
result. What makes this dialect different is what `Diff` cannot emit:
ClickHouse has no `ALTER` for a table's engine, its partitioning, its
primary key or — beyond appending columns the same statement adds — its
sorting key, and none for a column that takes part in any of them.
Those come back as refusals naming the remedy, which is always a new
table and a copy.

On a `ReplacingMergeTree` the sorting key deserves the emphasis it
gets: the engine collapses rows that share it, so the key is the
definition of "the same row" rather than a layout choice, and changing
it changes how many rows the table holds.

`clickhouse.Analyze` grades what a plan does carry — metadata, a
background rewrite, or a deletion with no way back. A ClickHouse
`ALTER` returns before its work is done (`mutations_sync` defaults to
0), so `system.mutations` is where a migration actually finishes.

## DuckDB

In-process and analytical: one file (or none — `""` is in-memory), no
server, columnar execution. It reads like PostgreSQL — `$N`
placeholders, double-quoted identifiers, `RETURNING`, `ON CONFLICT`,
CTEs and window functions — and `drops/duckdb` renders those the way
`drops/pg` does, then adds what DuckDB has on top: `QUALIFY`, `GROUP
BY ALL`, `ILIKE` beside `GLOB` and `SIMILAR TO`, and the analytical
aggregates (`approx_count_distinct`, `quantile_cont`, `arg_max`,
`list`).

Connect DuckDB's Go driver through `database/sql` and `drops/stdlib`.
That driver links DuckDB through cgo; the cost is the application's,
and drops' root module still has no dependencies.

For a database stored in Google Cloud Storage, the optional
[DuckDB adapter](../adapters/gocloud/duckdbgcs/README.md) runs each
operation on a local snapshot. See the [Cloud Run example](../examples/duckdb-cloud-run/README.md)
for conditional writes and a one-hour RAM and disk cache.

Differences that matter:

- **No `SERIAL`.** An auto-assigned key is a sequence and a default:
  `BigInt("id").PrimaryKey().DefaultNextval(seq)`, with `seq` created
  first — `CreateAll` orders it.
- **Two types do not survive the obvious Go type.** A `UUID` read into
  a `string` arrives as sixteen raw bytes and nothing fails, and `JSON`
  arrives already decoded into a map. `UUID` columns are
  `duckdb.UUIDString` and `JSON` columns `duckdb.JSONDoc`, whose `Scan`
  accepts either form. `DECIMAL` reads back as `float64`, which is what
  the driver converts it to.
- **`UBIGINT` cannot bind 2⁶³ or more through `database/sql`**, whose
  default argument conversion refuses a `uint64` with the high bit set.
- **Constraints are fixed at `CREATE TABLE`.** `ALTER TABLE` cannot add
  or drop a primary key, `UNIQUE`, `CHECK` or foreign key, and it
  refuses `SET NOT NULL`, a type change or a dropped column on a table
  that has an index or that another table's foreign key references.
  `Diff` drops and re-creates indexes around a change that needs it,
  and reports the rest as refusals; `Push` runs nothing when there is
  one. `Push` runs a plan in one transaction — DuckDB's DDL is
  transactional — and refuses to drop a table or a column without
  `AllowDrops`.
- **Constraint names are not kept.** DuckDB names constraints itself,
  so snapshots key them by what they constrain, and a `CHECK` is
  compared after normalisation (DuckDB stores it fully parenthesised).
- **`UPDATE` and `DELETE` without a `WHERE` are refused** with
  `ErrUnboundedWrite` unless the builder says `All()`.
- **Files are sources.** `ReadParquet`, `ReadCSV` and `ReadJSON` are
  `FROM` sources with the paths bound as parameters and the options
  validated and rendered as literals (DuckDB will not bind them).
  `Shaped(t)` aliases a file as a declared table so the table's typed
  columns query it. `CopyTo` writes a table or a query out as Parquet,
  CSV or JSON, with `PartitionBy` for hive-style directories, and
  `CopyFrom` loads a file into a table. `INSERT … BY NAME`
  (`FromQueryByName`) matches a file's columns by name, not position.
- **Other databases attach.** `Attach` mounts another DuckDB file (or a
  SQLite or Postgres database, by `AttachType`), optionally read-only;
  `NewCatalogTable` declares a table that lives in it.
  `Introspect` and `Push` stay in the current database.
- **Nested types are typed.** `List`, `Array`, `Map` and `Struct`
  columns scan into `ListOf[T]`, `MapOf[K, V]` and `StructOf`. The
  driver binds neither a struct nor a map, and binds a list only if the
  Go element type matches exactly, so maps and structs are written as
  literals with their values bound (`MAP {$1: $2}`, `{'f': $1}`).
  `Diff` compares nested types in the catalogue's spelling, so they do
  not show up as drift.
- **Sampling and profiling.** `SampleRows` / `SamplePercent` render
  `USING SAMPLE`; `Summarize` profiles a table or a query.

- **Global filters and soft delete.** `AddFilter(name, func(t) pred)`
  puts a predicate on every SELECT, UPDATE and DELETE that names the
  table — in the WHERE for the FROM table, in the ON for a joined one,
  rebuilt for an alias. `IgnoreFilters(names...)` steps around some,
  `Unscoped()` around all. `SoftDelete(t)` adds a managed `deletedAt`
  and its filter; entities get `SoftDeleteByID` and `Restore`.
- **Retry on write conflicts.** DuckDB's concurrency control is
  optimistic: a write to a row another open transaction wrote fails at
  once. `WithRetry(DefaultRetryPolicy())` makes `InTx` re-run the
  transaction on that error (and only that one — a duplicate key at
  commit is not retried). A conflict on an attached DuckLake catalogue,
  which surfaces at commit, counts too.
- **Keyset pagination.** `NewCursorSpec(KeyDesc(At), KeyAsc(ID))`,
  `After(spec, cursor)` on a SELECT and `Page(ctx, spec, cursor, n)` on
  an entity query, with an opaque typed cursor.
- **Tracing and logging.** `WithTracer` opens a span per statement;
  `LoggerHook` is drops' dialect-neutral logger.

What it does not have yet: row-level tenancy, audit, the outbox and
relations. Tenancy is deliberately absent rather than late: it would
put DuckDB under the tenant policy block the other dialects share, and
for an embedded engine a database file per tenant (`Attach`) is
usually the stronger isolation.

## Qdrant

Not SQL. A focused HTTP client (net/http and encoding/json only) for
collections, points, search, recommend and scroll, plus a filter DSL.

Through [`drops/vector`](vector-search.md) it also satisfies the same
portable search interface as pgvector and ClickHouse.

## Cloudflare D1

SQLite with a service around it, so everything in the SQLite section
holds and this is only about the service. Use `cloudflare/d1` as the
`drops.Driver` under `sqlite.New`.

Four differences decide whether a SQLite schema ports:

- **No interactive transactions.** `Begin` buffers writes and ships
  them as one batch at commit; a `Query` inside a transaction is
  refused rather than run outside it. Read-modify-write inside a
  transaction has to become a conditional statement.
- **100 bound parameters per statement.** An `IN (?, ?, …)` over a
  slice meets it at a hundred values. One JSON parameter and
  `IN (SELECT value FROM json_each(?))` is the way through.
- **1 MB per query response**, and no streaming — the result set
  arrives whole inside an HTTP response. Page with `LIMIT` or a
  keyset cursor.
- **No `ATTACH`, no `PRAGMA`, no extensions, no user-defined
  functions, and no schemas.** Foreign keys are always enforced, so
  the local dialect's "did you forget `PRAGMA foreign_keys=ON`?"
  failure cannot happen; FTS5 and a named schema do not port.

Rows arrive as JSON, which loses SQLite's type information. The driver
puts it back: integers past 2^53 keep their low bits, a `BOOLEAN`
column's 1 and 0 scan into a `*bool`, and four date/time spellings
scan into a `time.Time`. Constraint failures keep SQLite's own
message, so `errors.Is(err, sqlite.ErrUniqueViolation)` answers here
exactly as it does against a file.

One more difference decides whether a *deployment* ports, and it is
not visible in a schema at all: D1 can serve reads from replicas, and
a replica is allowed to be behind. A SQLite file cannot go backwards
between two reads; a replicated D1 database can. `d1.Session` is what
puts that right, and it needs the Worker-binding transport —
Cloudflare does not offer sessions over the REST API.

[cloudflare.md](cloudflare.md) has the rest: the two transports, the
session, and `d1.Admin` for the databases themselves — which is what
makes database-per-tenant a real option against D1's 10 GB ceiling.

## Porting between them

The builder chain is dialect-agnostic — placeholders and identifier
quoting come from the `drops.Dialect` installed on the Builder — so
moving a query usually means swapping the import. Moving a *schema*
means checking the type mapping, since the constructors are named for
parity but the underlying types differ. The tables above are where the
surprises are.

## The shared engine

`drops/engine` holds the query generation that is the same problem on
every database. PostgreSQL, MySQL, SQLite, ClickHouse and DuckDB are
built on it. It needs only a `drops.Dialect` for quoting and
placeholders, so a dialect of your own can use it too.

What differs between databases is what their planner can do with a form,
and the dialect says so:

| Dialect | `engine.Capabilities` | Keyset guard |
|---|---|---|
| PostgreSQL, SQLite | `RowSeek` | `(a, b) > (?, ?)` |
| MySQL, MariaDB, ClickHouse | `DisjunctionSeek` | `a > ? OR (a = ? AND b > ?)` |
| DuckDB, or an unknown planner | none | `a >= ? AND (a > ? OR (a = ? AND b > ?))` |

```go
guard := engine.Seek([]engine.SeekKey{
    {Col: created, Value: last.Created, Desc: true},
    {Col: id, Value: last.ID, Desc: true},
}, engine.Capabilities{RowSeek: true})
sql, args := drops.StringWithDialect(myDialect, guard)
```

`PerKeyLateral`, `PerKeyUnion` and `PerKeyWindow` cap rows per parent.
Use the first two only when an index starts with the key. The latest 3 of
2,000 children for each of 50 parents took, on one machine:

| | No cap | `PerKeyWindow` | `PerKeyUnion`, indexed |
|---|---|---|---|
| MariaDB | 71 ms | 237 ms | 6 ms |
| SQLite | 132 ms | 150 ms | 1.1 ms |

On MySQL the index is found when it is declared with `AddIndex`. On
SQLite, say so with `Indexed()`:

```go
db.Find(Authors).WithRel("posts", func(r *sqlite.RelConfig) {
    r.OrderBy(PostID.Desc()).Limit(3).Indexed() // INDEX (author_id, id)
})
```

`ResultCache` answers a statement from a `cache.Cache`. See
[caching](caching.md#any-select-on-any-dialect). Nothing in the package resolves
request-scoped filters: pass it statements your dialect has already
scoped.
