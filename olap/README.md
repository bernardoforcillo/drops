# OLAP over typed streams

A plan groups data from one or more sources in Go. It accepts a Drops
SELECT builder, an [Iceberg scan](../adapters/iceberg/README.md), a slice
of Go values or a custom stream. A stream calls the visitor for each row
and stops on the first error. The core module has no external dependencies.

Run the [top countries example](example_test.go) from the repository root.

```sh
go test ./olap -run '^ExamplePlan_Analyze$' -v
```

The example combines two sources. Four sales produce three groups and
the top two both total 500 cents. The country code breaks the tie.

## Choosing a source

| Input | Adapter | What the plan reads |
|---|---|---|
| PostgreSQL, MySQL, SQLite, D1, ClickHouse or DuckDB SELECT | `olap.FromRows[Sale](query)` | A new cursor on each run |
| Iceberg | `olap.FromRows[Sale](scan)` | Projected columns from the selected snapshot |
| Go slice or Qdrant hits | `olap.FromSlice(rows)` | The supplied values in slice order |
| Custom reader | `olap.Stream[T]` | Values passed to the visitor |

Use the scanner's `drop:"amount_cents"` tag for a column named
`amount_cents`. Use a pointer field for a nullable number and decide how
to handle nil in the reducer. For a custom reader, check the context,
return the first visitor error and release resources before returning.
Each run opens its sources again. Keep the transaction open through
`Run` or `Analyze` when a source uses a transaction.

## Grouping and ranking

```go
type Sale struct {
    Region string
    Cents  int64
}

plan := olap.Plan[Sale, string, int64]{
    Where: func(s Sale) bool { return s.Cents > 0 },
    Key:   func(s Sale) string { return s.Region },
    Add: func(total *int64, s Sale) error {
        *total += s.Cents
        return nil
    },
    Compare: func(a, b olap.Group[string, int64]) int {
        return cmp.Compare(b.Value, a.Value)
    },
    MaxGroups: 10_000,
    Limit:     10,
}
top, err := plan.Run(ctx, olap.FromRows[Sale](query), olap.FromSlice(pending))
```

The example imports `cmp` and `github.com/bernardoforcillo/drops/olap`.
The query projects `region` and `cents`. Both inputs must represent
distinct rows if a sale should count once. Use a composite struct key for
multiple dimensions. Use `olap.Reduce` for one aggregate without a key.

The engine reads each input once and holds one accumulator per group.
It applies `Where` before grouping, then `Having`, stable ordering and
`Limit`. Without a comparator groups follow first appearance. A zero
limit is unbounded. `MaxGroups` stops a runaway aggregation with
`ErrGroupLimit`. It counts groups before `Having` and `Limit`.
Choose accumulator types and overflow and NULL handling in `Add`.

The accumulator starts at its Go zero value. An average can store a sum
and count, then divide after aggregation. To keep only countries with at
least 500 cents and break ties alphabetically, set these callbacks before
running the plan.

```go
plan.Having = func(g olap.Group[string, int64]) bool { return g.Value >= 500 }
plan.Compare = func(a, b olap.Group[string, int64]) int {
    if byRevenue := cmp.Compare(b.Value, a.Value); byRevenue != 0 {
        return byRevenue
    }
    return cmp.Compare(a.Key, b.Key)
}
```

With no tie breaker, equal totals retain first appearance. If the source
order can change, use a unique secondary key for a repeatable top N.

## Joining sources

The right input is indexed by key. Each left row emits one result per
match, including duplicate matches. A false key flag means NULL. Set
`LeftOuter: true` to receive unmatched rows with a nil right argument.
`Project` may retain the right row but must not modify it, because all
matches of that row share it.

```go
type Order struct { CustomerID int64; Cents int64 }
type Customer struct { ID int64; Country string }

join := olap.Join[Order, Customer, int64, Sale]{
    LeftKey: func(o Order) (int64, bool) { return o.CustomerID, true },
    RightKey: func(c Customer) (int64, bool) { return c.ID, true },
    Project: func(o Order, c *Customer) Sale {
        return Sale{Region: c.Country, Cents: o.Cents}
    },
}
sales := join.Stream(olap.FromRows[Order](orders), olap.FromRows[Customer](customers))
top, err := plan.Run(ctx, sales)
```

Build the smaller input on the right when the join permits it. A customer
with two matching records contributes the order amount twice. Filter or
deduplicate the customer source first if each order should count once.
For a nullable ID, return `0, false` for nil and `*id, true` otherwise.
With `LeftOuter`, handle a nil customer in `Project` before reading its fields.

## Parallel execution

Set `Workers` on the join and the plan to use more cores. Zero and one
run on the calling goroutine.

```go
// Set these before calling join.Stream, which captures the join by value.
join.Workers = runtime.GOMAXPROCS(0)
plan.Workers = runtime.GOMAXPROCS(0)
```

Results and their order are the same for any number of workers. Rows are
partitioned by key, so an accumulator needs no merge function and sees its
rows in input order. A single hot key therefore stays on one worker.

`Add`, `Having`, `Compare`, `LeftKey` and `Project` must be safe to call
concurrently. `Add` is never called concurrently for the same key. Sources,
`Where`, `Key`, `RightKey` and the stream visitor stay on the calling
goroutine. A panic in a worker is raised again on that goroutine. A join
buffers up to 512 probe rows per worker before it emits their matches.

Memory budgets apply to the workers together. Uncharged state stays below
one sixteenth of the limit. Rows queued between goroutines, up to 3,072
per worker, are not charged, so allow for them when rows are large.
Before Go 1.24 only plain `string`, `int`, `int32`, `int64`, `uint32`
and `uint64` keys spread over workers. Other keys use one partition.

## Optional budgets

| Goal | Plan settings | Behavior |
|---|---|---|
| Keep everything in memory | `Budget{}` | No state limit. Workers are available. |
| Fail on overflow | `MemoryBytes > 0` | Workers share the limit. Overflow returns `ErrMemoryBudget`. |
| Preserve input order on disk | `MemoryBytes > 0` and `SpillDir` | A single goroutine uses an indexed spill on overflow. |
| Batch disk writes | Same budget plus `BlockSpill: true` | The aggregate processes partitions in passes. |

Set `DiskBytes` to cap temporary file contents across operators. Zero
leaves disk usage uncapped. A spill-enabled plan runs serially even if
the data fits in memory. A join can also set its own budget before
calling `Stream`. A zero join memory limit inherits the plan budget.

Set the budget on the plan. The default zero budget keeps the original
in-memory execution path. A positive `MemoryBytes` without a spill
directory returns `olap.ErrMemoryBudget` on overflow.

```go
plan.Budget = olap.Budget{
    MemoryBytes: 64 << 20,
    SpillDir:    tempDir,
    DiskBytes:   1 << 30,
}
top, report, err := plan.Analyze(ctx, sales)
```

The plan shares the limit across the aggregate and its nested joins.
A join with its own budget also enforces that local limit. With a spill
directory, the engine can move a live join index or group state to
private temporary files on overflow. The directory must exist. Each
spilling operator opens up to 32 hash partitions, independent of the
number of keys. Each file has a 32 KiB index. A lookup follows the
bucket's key chain. Duplicate join values are linked in input order,
so a hot key can be streamed without loading its whole partition.
An optional disk limit counts file contents, including indexes and
superseded aggregate values, and returns
`olap.ErrDiskBudget` when exceeded. Temporary files are removed upon
completion, cancellation or error.

### Sequential block spill

Set `plan.BlockSpill = true` to append overflow rows to buffered
partitions. The engine saves the existing accumulators, then processes one
partition at a time. If a partition fills the budget, it appends deferred
keys for another pass. Updates for each key retain their original order.
The reducer must be independent across keys. Rows, keys and states must
round-trip through JSON. An oversized partition can require multiple
passes, which count towards the disk limit.

Set `join.Unordered = true` when the caller can accept a different output
order. On build overflow the join partitions both sides, then indexes
bounded chunks of probe rows while streaming the matching build partition.
This keeps a hot build key out of the in-memory index. It can use up to
32 files per side. Use an explicit tie breaker for rankings. The default
join preserves left order and duplicate order. A downstream eviction
after probing begins still uses the ordered index.

The memory budget estimates retained state using the inline Go value,
its JSON encoding and a fixed allowance per entry. It excludes caller
memory, source buffers, transient allocations and runtime overhead.
Budgeted values must be JSON-encodable. Disk mode requires
lossless JSON round trips and stable value keys such as strings and
integer IDs. Use exported fields. A lossy encoding returns
`olap.ErrSpillValue`. A single entry and the returned groups must fit
the budget. With a positive `Limit`, disk mode retains only the best
groups, breaking ties by first appearance.

## Execution report

`Analyze` executes the plan once and returns the same results as `Run`
plus a report, including on failure. The report tracks peak combined
memory and disk usage. Each operator reports its input and output rows,
peak retained memory, spill flag, file count, bytes and I/O counts, and elapsed
time including its inputs. A join counts both sides. A group counts
rows before filtering and groups after the limit. The report covers
the Go operators, with database and catalog work included in timing.
Unbounded analysis also estimates memory. For types without a JSON
encoding it counts only inline values and the entry allowance.
Use `olap.AnalyzeStream` to profile a join without an aggregate. I/O
counts are file reads and writes issued by the engine. They exclude
filesystem metadata and may differ from physical disk operations.

Use `errors.Is` with `olap.ErrMemoryBudget`, `olap.ErrDiskBudget` or
`olap.ErrSpillValue`. `Run` and `Analyze` return no partial groups on
failure. `AnalyzeStream` may already have delivered rows to its visitor.

```go
top, report, err := plan.Analyze(ctx, sales)
for _, op := range report.Operators {
    fmt.Printf("%s: %d in, %d out, spilled=%t, read=%d, wrote=%d\n",
        op.Name, op.InputRows, op.OutputRows, op.Spilled, op.BytesRead, op.BytesWritten)
}
if err != nil {
    return err
}
fmt.Println(top)
```

Compare `report.PeakMemoryBytes` with the plan limit. Operator peaks can
occur at different times. Use `report.Duration` for elapsed time because
the aggregate already includes time spent in the join.

## Benchmark

The block benchmark measures the join, aggregation and complete query
separately. Set the input size and run three samples per distribution.

```sh
DROPS_OLAP_BENCH_KEYS=1000000 go test ./olap -run '^$' -bench '^BenchmarkBlockSpill$' -benchmem -benchtime=1x -count=3
```

The spill budget is eight bytes per input key, or 8,000,000 bytes for a
million rows per side. Compare median times for each mode. For process
peak memory, run each case in a fresh process and record the operating
system's peak resident memory. This includes inputs, setup and the
untimed verification run. The report's peak state covers retained
operator data only.

`BenchmarkWorkers` runs the complete query with 1, 2, 4, 8 and 16 workers
on 131,072 rows per side by default. Compare the unbounded run with a
64 MiB memory budget and no spill directory.

```sh
go test ./olap -run '^$' -bench '^BenchmarkWorkers$' -benchmem -benchtime=1x -count=3
```

From the repository root, run the same join, group and top-10 query
with no budget, a budget large enough for memory and a budget that
forces spill. The default uses 16,384 build and probe rows each.
The skewed case assigns half the build rows to one key.

```sh
go test ./olap -run '^$' -bench '^BenchmarkPartitionedSpill$' -benchmem -benchtime=1x -count=3
DROPS_OLAP_BENCH_KEYS=1000000 go test ./olap -run '^$' -bench '^BenchmarkPartitionedSpill$/^uniform$' -benchmem -benchtime=1x
```

In PowerShell set `$env:DROPS_OLAP_BENCH_KEYS = '1000000'` before the
second command. The benchmark checks the ranking against the unbounded
result. It times `Run` and collects peak estimated state, disk usage,
files and I/O from a separate `Analyze` execution. Go's `B/op` reports
total allocation over an iteration, not the peak retained state. Disk
results depend on the filesystem backing the temporary directory.

See the [PostgreSQL and Iceberg test](../adapters/iceberg/query_test.go)
for a revenue query with a shared budget and an explicit tie breaker.

Project and filter at the source when possible. A plan runs in process
and does not impose a common transaction or snapshot on independent
sources. When [caching results](../docs/caching.md#composing-a-cache-for-any-dialect)
with `cache.LoadJSON`, include all source revisions, tenant and plan
parameters in the key.
