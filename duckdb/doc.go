// Package duckdb is the DuckDB dialect for drops: typed tables and
// columns, SELECT / INSERT / UPDATE / DELETE builders, DDL, entities,
// and introspection with a drift check and a schema push — over the
// same swappable drops.Driver as every other dialect.
//
// DuckDB is an in-process analytical database. It reads like
// PostgreSQL — "$N" placeholders, double-quoted identifiers, RETURNING,
// ON CONFLICT, CTEs and window functions — and this package renders
// all of those the way drops/pg does. What it adds is what DuckDB has
// and PostgreSQL does not: QUALIFY, GROUP BY ALL, ILIKE beside GLOB and
// SIMILAR TO, and the analytical aggregates (approx_count_distinct,
// quantiles, arg_max, list).
//
// # Connecting
//
// drops imports no driver. DuckDB's Go driver is a database/sql
// driver, so the usual connection goes through drops/stdlib:
//
//	sqlDB, err := sql.Open("duckdb", "analytics.duckdb") // "" for in-memory
//	db := duckdb.New(stdlib.New(sqlDB))
//
// The driver links DuckDB itself through cgo. That cost is the
// application's, not this package's: the root module keeps its
// promise of no dependencies.
//
// # Declaring a schema
//
// DuckDB has no SERIAL and no AUTOINCREMENT. An auto-assigned key is a
// sequence and a DEFAULT:
//
//	var usersID = duckdb.NewSequence("users_id_seq")
//	var Users   = duckdb.NewTable("users")
//	var UserID  = duckdb.Add(Users, duckdb.BigInt("id").PrimaryKey().DefaultNextval(usersID))
//	var Email   = duckdb.Add(Users, duckdb.Varchar("email").NotNull().Unique())
//
//	schema := duckdb.NewSchema(Users).AddSequence(usersID)
//	for _, stmt := range duckdb.CreateAll(schema) { db.ExecExpr(ctx, stmt) }
//
// Each column type reads back as the Go type DuckDB's driver produces
// for it. Two do not survive the obvious choice, and use a type of
// this package instead: a UUID read into a string arrives as sixteen
// raw bytes ([UUIDString] fixes that), and JSON arrives already
// decoded ([JSONDoc] accepts both forms).
//
// # What DuckDB's ALTER TABLE cannot do
//
// Constraints live where CREATE TABLE put them. DuckDB cannot add or
// drop a primary key, UNIQUE, CHECK or foreign key on an existing
// table, and it refuses NOT NULL changes, type changes and dropped
// columns on a table that has an index or is referenced by a foreign
// key. [Diff] knows all of this: it drops and re-creates indexes around
// a change that needs it, and reports every change it cannot express
// as a [Refusal] rather than planning a statement DuckDB will reject.
// [Push] runs a plan only when it has no refusals, inside one
// transaction, and refuses to drop tables or columns unless told to
// with [AllowDrops].
//
// # Files, other databases and nested types
//
// A file is a FROM source, and a declared table can describe it:
//
//	src := duckdb.ReadParquet("events/*.parquet").Shaped(Events)
//	db.Select(Kind, duckdb.CountAll()).FromExpr(src).GroupBy(Kind)
//
// CopyTo writes a table or a query out (Parquet, CSV or JSON, with
// PartitionBy for hive-style directories) and CopyFrom loads a file.
// Attach mounts another database; NewCatalogTable declares a table in
// it. List, Array, Map and Struct columns scan into ListOf, MapOf and
// StructOf. The driver cannot bind a map or a struct, so those are
// written as literals with each value bound.
//
// # Production patterns
//
// Tables carry global filters (AddFilter, SoftDelete) that every
// SELECT, UPDATE and DELETE applies unless it opts out with
// IgnoreFilters or Unscoped. InTx retries write-write conflicts — the
// way DuckDB's optimistic concurrency reports two transactions writing
// one row — under a RetryPolicy (WithRetry). Entity queries page by
// keyset (Page, with a CursorSpec), and WithTracer and LoggerHook
// observe every statement.
//
// # What is not here
//
// Row-level tenancy, audit and the outbox of drops/pg are not part of
// this package. DuckDB is embedded — one process owns the file — and a
// database file per tenant, mounted with Attach, isolates tenants more
// strongly than a predicate can. If row-level tenancy is wanted, it
// will arrive the way it did in the other dialects, with the tenant
// policy block and the tests that hold it.
package duckdb
