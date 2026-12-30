# Iceberg scans for Drops

This optional module uses Apache Iceberg Go and Arrow. It requires Go
1.26.3 or later. From the repository checkout run `go test ./...` in
this directory. The test creates a temporary local catalog and writes
Parquet data, then reads it through Drops without a remote service.

To run the cross-source test, set `DROPS_PG_DSN` to a PostgreSQL test
database with permission to create temporary tables. Run
`go test -v -run TestPostgresIcebergRevenue .` in this directory. The
test joins a temporary orders table with active customers in a local
Iceberg catalog. It compares the top countries with and without a budget
and forces a disk spill using a small limit. The orders table is dropped
at transaction end.

Use an existing Iceberg catalog. The caller owns its configuration,
credentials and lifetime. The following example imports
`github.com/apache/iceberg-go/table`, `github.com/bernardoforcillo/drops`
and `github.com/bernardoforcillo/drops/adapters/iceberg`.

```go
type Order struct {
    Region string
    Amount *int64
}

source := iceberg.FromCatalog(cat, table.Identifier{"sales", "orders"},
    table.WithSelectedFields("region", "amount"),
    table.WithLimit(100),
)
orders, err := drops.All[Order](ctx, source)
```

For large scans use `drops.Each` or `olap.FromRows[Order](source)` with
a [typed plan](../../olap/README.md). `FromCatalog` loads fresh metadata
on each execution. `FromTable` uses an already loaded table. Pass native
scan options such as `table.WithSnapshotID`, `table.WithRowFilter` and
`table.WithArrowBatchSize` to the reader.

The adapter exposes flat scalar columns. It copies text and binary
values before releasing the Arrow batch. Dates and timestamps map to
`time.Time`, decimals and times to strings, and nullable columns to
pointers or `sql.Scanner` destinations. Unsupported types return an
error when scanned. Use an explicit projection to omit nested columns.

The adapter is read-only. It implements `drops.RowSource`, so it works
with the shared scanner and OLAP engine. SQL execution, catalog changes
and table writes remain outside the adapter. The design is inspired by
[Iceblood](https://github.com/nicosuave/iceblood).
