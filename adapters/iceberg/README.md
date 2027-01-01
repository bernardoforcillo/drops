# Iceberg scans for Drops

This optional module uses Apache Iceberg Go and Arrow. It requires Go
1.26.3 or later. Install it in your application.

```sh
go get github.com/bernardoforcillo/drops/adapters/iceberg@v0.10.1
```

## Read a projection

Use an existing Iceberg catalog. The caller owns its configuration,
credentials and lifetime. The following example imports
`github.com/apache/iceberg-go/table`, `github.com/bernardoforcillo/drops`
and `github.com/bernardoforcillo/drops/adapters/iceberg`.

```go
type RegionalOrder struct {
    Region string
    Amount *int64
}

source := iceberg.FromCatalog(cat, table.Identifier{"sales", "orders"},
    table.WithSelectedFields("region", "amount"),
    table.WithLimit(100),
)
orders, err := drops.All[RegionalOrder](ctx, source)
```

Use `drops.One[RegionalOrder]` for the first row or `drops.Each` for a large scan.
The visitor can return an error to stop early. Drops closes the cursor
on completion, cancellation or error. If you call `source.Rows(ctx)`
directly, close the cursor yourself.

## Choose a snapshot

`FromCatalog` resolves the table on every read. `FromTable` reuses the
metadata of a loaded table. To repeat a report against a specific
snapshot, pass its ID. It must still be available in the table metadata.

```go
// loaded is a *table.Table. snapshotID is an int64.
scan := iceberg.FromTable(loaded,
    table.WithSnapshotID(snapshotID),
    table.WithSelectedFields("region", "amount"),
    table.WithArrowBatchSize(1024),
)
err := drops.Each(ctx, scan, func(o RegionalOrder) error {
    if o.Amount == nil {
        return nil
    }
    return record(o.Region, *o.Amount)
})
```

The batch size controls how many rows the reader delivers together.
`table.WithLimit` caps the scan. Use `table.WithRowFilter` to restrict
rows before handing them to the Go plan.

## Column mapping

| Arrow column | Go value |
|---|---|
| Boolean | `bool` |
| Int32, Int64 | `int32`, `int64` |
| Float32, Float64 | `float32`, `float64` |
| String, LargeString | `string` |
| Binary, LargeBinary, FixedSizeBinary | `[]byte` |
| Date32, Timestamp | `time.Time` |
| Time64, Decimal128 | `string` |

Use a pointer or a nullable `sql.Scanner` for NULL. For example,
`Amount *int64` distinguishes a missing amount from zero. Use a
`drop:"customer_id"` tag to match a snake_case name. The adapter copies
text and binary data before releasing the Arrow batch. Project flat
scalar columns explicitly to omit nested fields. Scanning an unsupported
type returns an error.

The adapter is read-only. It implements `drops.RowSource`, so it works
with the shared scanner and OLAP engine. SQL execution, catalog changes
and table writes remain outside the adapter. The design is inspired by
[Iceblood](https://github.com/nicosuave/iceblood).

## Join PostgreSQL orders with Iceberg customers

The [revenue example](query_test.go) reads orders inside a PostgreSQL
transaction and builds the right side of the join from active customers.
Import `github.com/apache/iceberg-go` as `ice` and
`github.com/bernardoforcillo/drops/olap`.

```go
active := iceberg.FromCatalog(cat, table.Identifier{"sales", "customers"},
    table.WithSelectedFields("id", "country"),
    table.WithRowFilter(ice.EqualTo(ice.Reference("active"), true)),
)
sales := join.Stream(olap.FromRows[order](query), olap.FromRows[customer](active))
top, report, err := plan.Analyze(ctx, sales)
```

Use the `order`, `customer` and `sale` projections in the linked example.
The inner join skips NULL customer IDs. The
[OLAP guide](../../olap/README.md#optional-budgets) explains how the
join and group state share the budget. A PostgreSQL transaction and a
pinned Iceberg snapshot are independent. Choose both revisions together
if the report needs a consistent cut of the data.

## Verify locally

From the repository root, run `go test -C adapters/iceberg ./...`.
The scan test writes Parquet to a temporary catalog and reads it back.
For the cross-source test, set `DROPS_PG_DSN` to a PostgreSQL test database
with permission to create temporary tables.

```sh
go test -C adapters/iceberg -v -run '^TestPostgresIcebergRevenue$' .
```

The test expects FR and IT at 500 cents each, then DE at 50. It checks
the same ranking without a budget, with a 64 MiB limit and with a
384-byte limit that forces spill. With 384 bytes and no spill directory,
it expects `olap.ErrMemoryBudget`. The temporary orders table is dropped
at transaction end.
