# One table, three engines

Three questions, three engines that answer them well:

- *Give me this row, and change it.* — PostgreSQL.
- *Give me a count by month across two years.* — ClickHouse.
- *Find me things like this one.* — Qdrant.

drops is the only Go ORM that speaks all three. That counted for
nothing while keeping one table in agreement across them was the
application's problem: three schema declarations to keep in step by
hand, and three ingestion paths to write.

`drops/mirror` is that problem solved.

## Derive the analytics schema

```go
chDocs, err := mirror.DeriveClickHouse(Docs,
    mirror.WithDatabase("analytics"),
    mirror.WithPartitionBy(clickhouse.Func("toYYYYMM", DocCreatedAt)),
)
```

```sql
CREATE TABLE "analytics"."docs" (
    "id" Int64,
    "title" String,
    "lang" Nullable(String),
    "created_at" DateTime64(6, 'UTC'),
    "_drops_version" UInt64,
    "_drops_deleted" UInt8
) ENGINE = ReplacingMergeTree("_drops_version")
ORDER BY ("id")
PARTITION BY (toYYYYMM("created_at"))
```

The analytics schema is a *function* of the transactional one. Add a
column in Postgres and it appears here; the two cannot drift the way
two hand-written declarations do.

The type mapping is deliberately lossless-or-wider rather than exact:
`date` becomes `Date32` because `Date` stops at 2149 and wraps;
timestamps become `DateTime64(6)` because Postgres stores microseconds
and `DateTime` holds seconds; a bare `numeric` becomes `String` rather
than a silently chosen `Decimal` width.

## Read it back

Two additions come with the mirroring, and reads have to account for
both:

```go
db.Select().From(chDocs).Final().Where(mirror.NotDeleted(chDocs))
```

`FINAL` forces the merge that collapses superseded versions — without
it a row updated twice appears twice. `NotDeleted` drops the
tombstones. Neither is free, which is the honest cost of mirroring a
mutable table into an append-only store. For a table that is only ever
inserted into, pass `WithEngine` a plain `MergeTree` and skip both.

## Why the outbox and not the changefeed

drops offers two ways to observe row changes, and only one can back a
mirror.

`pg.Subscribe` is a LISTEN/NOTIFY feed. It is low-latency and it
**drops events when the consumer falls behind** — a deliberate choice
that keeps a slow subscriber from growing memory without bound. For a
cache warmer that is correct. For a mirror it is not: a dropped event
is a row that is silently wrong in ClickHouse until something else
happens to touch it, and nothing tells you.

The outbox is durable. Rows are written in the same transaction as the
mutation, drained with retries, and marked published only once a sink
has accepted them:

```go
err := db.InTx(ctx, func(tx *pg.DB) error {
    if err := DocEntity.Update(tx, ctx, &doc); err != nil {
        return err
    }
    return mirror.EmitChange(ob, tx, ctx, mirror.Change{
        Op:  mirror.OpUpdate,
        Key: strconv.FormatInt(doc.ID, 10),
        Row: map[string]any{"id": doc.ID, "title": doc.Title, "lang": doc.Lang},
    })
})
```

Either both land or neither does. The mirror can never be told about a
row that rolled back, nor miss one that committed.

Delivery is therefore at-least-once, which is why every sink here is
idempotent: the ClickHouse mirror is a `ReplacingMergeTree` keyed on
the primary key with a version column, so replaying a change converges
rather than duplicating, and Qdrant's upsert is idempotent by
construction.

## Or read the log instead

The outbox asks every writer to cooperate. PostgreSQL is already
writing every change down for its own replication, and
`mirror.LogicalSource` reads that record instead — nothing is asked of
the writer, a path nobody remembered to instrument is mirrored anyway,
and the ordering is the database's own commit order rather than a
per-key one.

```go
stream, _ := pg.Stream(db, ctx, "mirror_docs", 0, nil)
src, _ := mirror.NewLogicalSource(stream, mirror.LogicalOptions{
    Tables: map[string]string{"docs": "id"},
})
go src.Run(ctx)
```

With `drops/pgxdriver` the stream decodes `pgoutput` over a replication
connection. One slot can feed several tables: put them all in `Tables`
and give the pump a `mirror.NewTableRouter` with one sink per table. An
update that leaves a large (TOASTed) value alone arrives with that
column in `Change.Unchanged`, and `DuckDBSink` keeps the stored value.

What it costs instead is operational: a replication slot is a
server-side object that outlives the process, and an abandoned one
retains WAL until the volume fills. [cdc.md](cdc.md) is that story in
full, including the snapshot handoff that lets an initial fill and the
stream that follows it join with no gap and no overlap — which is the
seam the version bands below only make *survivable*.

Take the outbox when the mirror carries something the row does not — a
derived field, a join, an event the application invents. Take the log
when the mirror is a copy of rows, which is the common case. **Do not
point both at one mirror**: they number their changes independently in
the same version band, so the higher number would win regardless of
which was newer.

## Run it

```go
src, _ := mirror.NewOutboxSource(ob)

chSink, _ := mirror.NewClickHouseSink(chDB, chDocs)
qSink, _ := mirror.NewQdrantSink(qc, "docs", embed)

pump, _ := mirror.NewPump(src, chSink, qSink)
go pump.Run(ctx)
```

`embed` is yours — it is the one step drops cannot do for you, being a
call to whichever model you chose over whichever fields you consider
the document. Returning a nil vector skips the row, which is how you
say "this change does not touch the index".

The pump is deliberately small, and the interesting decisions are what
it refuses to do:

- It does not acknowledge a batch any sink rejected.
- It stops at the first failing sink rather than widening the window in
  which the two disagree.
- It retries a failing batch instead of skipping it. Falling behind is
  the correct failure mode for a mirror; diverging is not.

Use `Step` instead of `Run` to drive it from your own scheduler.

### A sink whose far end is not a store

`mirror.NewQueuesSink(q)` publishes each change to a
[Cloudflare Queue](cloudflare.md#queues) instead of writing it
anywhere. That is the mirror for the thing that is not a copy of the
table: a Worker that invalidates a cache, a job that re-indexes a
document, a webhook to a system drops knows nothing about. The pump,
the outbox and the ordering are identical; only the far end differs.

```go
sink, _ := mirror.NewQueuesSink(queues.New(cf).Queue(queueID))
```

It is not a `VersionAwareSink`, and for the same structural reason
`QdrantSink` is not — a queue holds nothing to compare a version
against. So a fill-mode reseed refuses it, and the consumer has to
deduplicate for itself. `Change.Key` and `Change.Version` travel in
every message for exactly that: a consumer keeping the highest version
it has seen per key is deduplicated against both the pump's retries
and the queue's own at-least-once redeliveries.

`WithQueuesEncoder` is where a row too wide for a 128 KB message
becomes a reference, and where columns that have no business leaving
the database are dropped. Returning `nil` drops the change entirely.

## Or into DuckDB

For analytics that live inside the application — a desktop tool, a
single-node service, a nightly export to Parquet — the mirror can be a
DuckDB file instead of a ClickHouse cluster:

```go
docs, _ := mirror.DeriveDuckDB(Docs, mirror.WithDuckDBSchema("analytics"))
_, err := duckdb.Push(ctx, ddb, duckdb.NewSchema(docs))
sink, _ := mirror.NewDuckDBSink(ddb, docs)
```

The types map almost one to one (`MapDuckDBType`): `timestamptz`,
`interval`, `time`, `jsonb` and `bytea` keep their meaning instead of
becoming strings. The difference from ClickHouse is in the write.
DuckDB has real upserts, so the sink writes each batch as one
`INSERT … ON CONFLICT (key) DO UPDATE … WHERE EXCLUDED._drops_version >
_drops_version`: the mirror holds one row per key, reads need no
`FINAL`, and a write older than the stored row does nothing. That
makes `DuckDBSink` a `VersionAwareSink`, so a fill-mode reseed can
write through it.

Every column but the key is nullable in the mirror, because a
tombstone for a key the mirror has never seen carries only the key.
The same fact makes evolution trivial: a column added at the source is
a nullable `ADD COLUMN`, which DuckDB always accepts, so re-deriving
and calling `duckdb.Push` is the whole migration. `Verifier` and
`Evolver` are ClickHouse-only for now.

DuckDB is embedded, and one process owns a database file for writing:
run the pump in the program that opened it.

## What a delete looks like

ClickHouse has no cheap row delete, so a mirrored delete is an ordinary
insert with the tombstone marker set and a version above the row it
retires. DuckDB keeps a tombstone too, with every column but the key
set to NULL — the stored version is what stops an older write from
bringing the row back — and `NotDeletedDuckDB` filters it out of
reads. Qdrant gets a real point delete. Within a batch, changes are
applied in runs of the same kind rather than reordered into
all-upserts-then-all-deletes — a batch that creates a key and then
removes it has to end with the point gone.

## Seed it

A pump only carries changes that happen after it starts. Everything
already in the table is invisible to it, and so is everything that
happened while a sink was down and the outbox was truncated out from
under it. `Reseeder` walks the source and replays it.

```go
seed, _ := mirror.NewFillReseeder(db, docs, chSink)
seed = seed.Named("docs-into-clickhouse").ChunkSize(5000)

if err := seed.Run(ctx); err != nil {
    // interrupted; Run again and it resumes at the next unseeded key
}
```

The first scan includes negative keys and zero. Each chunk saves its
last key in the same PostgreSQL transaction as its database writes.
A restart with the same job name resumes strictly after that key, even
when the key is zero. External sinks can receive a chunk again if they
accepted it before the transaction failed.

If an earlier version skipped nonpositive keys, use a fresh job name
to rescan the table. Existing checkpoints retain their position.

The key can be an integer, text, varchar or uuid. An integer key is
saved in the state table's `lastID` column. A text or uuid key is saved
in `lastKey`, and the database compares and orders it, collation
included. `pg.NewBackfillStateTable` declares both columns. A state
table created before 0.10.1 needs the new one before the first
text-key reseed:

```sql
ALTER TABLE "backfillJobs" ADD COLUMN "lastKey" text;
```

There are two modes, and the difference is which rows they can correct.

`NewFillReseeder` writes straight to the sinks in the seed band, below
every version a live write can produce. That makes it safe to run
against a live mirror: a row the pump already delivered wins, and only
the holes get filled. It cannot fix a row that is present but wrong,
because that row's version is in the live band and beats the seed.

That safety is a claim about *versions*, so it only holds for a sink
that reads them — which is why `NewFillReseeder` refuses one that does
not. `ClickHouseSink` qualifies: a `ReplacingMergeTree` resolves by
version, so a seeded row that arrives late still loses. `QdrantSink`
does not, and cannot: Qdrant's upsert is last-write-wins with no
version and no compare-and-set, so a seed applied after a live change
would overwrite it, permanently and silently. `QueuesSink` does not
either, and for a starker reason — a queue is not a store at all, so
there is nothing there to lose the race against. Reseeding either
therefore goes through repair mode, which is ordered by delivery
rather than by comparison.

`NewRepairReseeder` emits into the outbox, so the seed travels the
ordinary path and a running pump delivers it. That is what overwrites
a wrong value — and it is expensive, since every row passes through
every sink and a Qdrant mirror re-embeds the whole table. It locks
each chunk `FOR SHARE` before reading, which is what makes a
concurrent writer beat the seed rather than the other way around.

Two things a reseed cannot do, both for the same reason — it reads the
source, so it only learns about rows that are there:

- A key deleted from the source while the mirror was behind is
  invisible to it. Its stale mirror row survives untouched.
- A soft delete is a live row to the walk, so a repair pass reinserts
  it over the tombstone the application emitted. Give `Where` the same
  predicate the application means by "present" and the two agree.

## Check it

You cannot tell by looking whether a mirror is right. `Verifier`
compares the two.

```go
v, _ := mirror.NewVerifier(db, docs, chDB, chDocs)

rep, err := v.RangeSize(10_000).Verify(ctx)
if err != nil {
    // A pass that died half-way still reports what it compared, and
    // rep.Resume is where to carry on from. Check err first: Aligned
    // over a pass that compared nothing is true, and means nothing.
    log.Printf("verify stopped at %q: %v", rep.Resume, err)
}

for _, d := range rep.Divergences {
    log.Printf("%s %s: %s (%s wrote the mirror row)", d.Direction(), d.Key, d.Kind, d.Origin())
}
```

It compares in ranges by digest and only narrows the ranges that
disagree, so a clean mirror costs one scan of each side and a dirty one
costs detail exactly where the dirt is. Divergences are classified
rather than counted: a row the mirror never received reads differently
from one it received wrong, which reads differently again from one it
tombstoned while the source still has it. `Origin` adds the other half
of the diagnosis — which version band the surviving mirror row came
from, and therefore what can still overwrite it. A row in the seed
band can be corrected by another fill; one in the live band needs a
repair.

Neither engine computes the checksum. Both return rows, and every value
from either side is encoded in Go against the mirror column's declared
ClickHouse type. That is not fastidiousness — PostgreSQL and ClickHouse
disagree about the text of a value often enough that an engine-side
checksum reports divergence on a mirror that is perfectly correct.
Trailing zeros on a numeric, the rendering of a float, the timezone a
timestamp prints in. Encoding both sides against one schema is what
makes "12.30" and "12.3" in a `Decimal(10,2)` compare equal.

A pass proves less than it looks. Two engines admit no consistent cut,
so a row that changes between the two reads differs legitimately. The
mirror is read first and the source second, so every difference is at
least consistent with the mirror lagging — the normal, self-healing
state. `Recheck` is how a candidate is discharged: re-read the named
keys, and the ones that still disagree are real.

One cost worth knowing before you point this at a large table. A `uuid`
primary key is compared as text, because ClickHouse and PostgreSQL do
not order UUIDs the same way, and `toString(id)` is not monotone in a
ClickHouse table's sorting key. So on the mirror side each range is a
full `FINAL` scan rather than an indexed one, and the pass is quadratic
in the row count. Integer and text keys walk the index normally.

## Evolve it

The source table gains a column. The mirror does not, and the sink
keeps writing the old shape.

```go
ev, _ := mirror.NewEvolver(chDB, docs)
plan, _ := ev.Plan(ctx)

for _, s := range plan.Steps {
    fmt.Println(s.SQL, s.Args)
}
if err := plan.Refused(); err != nil {
    log.Fatal(err)
}
```

`Plan` reads the live mirror and compares it against the table the
source derives. It adds what the source gained and widens a type where
the widening provably cannot lose data. Everything else it refuses by
name — a drop, a narrowing, a key column, a cast it cannot prove — and
a refusal carries both the reason and the opt-in that would allow it,
so the plan is a conversation rather than a wall.

```go
ev.AllowDrop("legacyRef").AllowTypeChange("score")
```

The opt-in is per column on purpose. A single "yes, drop things" flag
would sweep along whatever drift appeared between the review and the
apply, which is the moment you least want a blanket permission.

A rename arrives as a drop plus an add, and no comparison of two
schemas can tell that apart from an unrelated pair. `Evolver` flags the
pair rather than guessing, and leaves the choice where it belongs.

It also compares the table's own shape, not only its columns: a sorting
key or a partitioning expression that no longer matches the derived one
is a refusal rather than a plan, because ClickHouse cannot change
either in place. That refusal matters more than it sounds. A mirror
whose `ORDER BY` has moved still accepts every insert, and
`ClickHouseSink` addresses its tombstones by the *derived* key — so
every delete lands under a key the table does not sort by, and deleted
rows stay visible through `FINAL` forever.

### The order matters, and it is not the same order twice

For an **add**, apply the DDL first, then build the replacement sink:

```go
_, err := ev.Apply(ctx)
sink, _ := mirror.NewClickHouseSink(chDB, ev.Target())
```

The running sink was built from a snapshot of the old columns, so it
names only those — ClickHouse fills the new one with its default until
the new sink takes over.

For a **drop** the order is the reverse: swap the sink first, then run
the DDL. A sink built before the drop still names the dropped column on
every insert, so the moment the `ALTER` lands ClickHouse rejects every
batch with `UNKNOWN_IDENTIFIER`, the pump stops acknowledging, and it
retries the same failing batch until you finish. `AllowPartial` is
there for exactly this: apply the adds, swap the sink, then come back
with `AllowDrop` for the removal.

A newly added column reads as its type's default for every row already
in the mirror. Backfilling it takes `NewRepairReseeder` — a fill writes
in the seed band and loses to every row the pump has already delivered,
so it would leave the new column empty on precisely the rows you wanted
to fill.
