package duckdb

import (
	"strconv"

	"github.com/bernardoforcillo/drops"
)

// duckdbDialect implements drops.Dialect for DuckDB.
type duckdbDialect struct{}

func (duckdbDialect) Name() string { return "duckdb" }

// Placeholder renders DuckDB's numbered bind marker. DuckDB accepts
// "?", "$N" and named parameters; the numbered form is the one that
// survives a statement repeating an argument, and the one drops/pg
// already renders, so a fragment shared between the two reads the same.
func (duckdbDialect) Placeholder(n int) string { return "$" + strconv.Itoa(n) }

// QuoteIdent double-quotes identifiers per the SQL standard, which
// DuckDB honours.
func (duckdbDialect) QuoteIdent(name string) string { return drops.StdQuoteIdent(name) }

// SupportsReturning reports true: DuckDB supports RETURNING on INSERT,
// UPDATE and DELETE.
func (duckdbDialect) SupportsReturning() bool { return true }

// Dialect is the DuckDB dialect value. Every builder a [DB] creates
// carries it; pass it to drops.WithDialect or drops.StringWithDialect
// to render a fragment the DuckDB way outside one.
var Dialect drops.Dialect = duckdbDialect{}

// ToSQL renders e with the DuckDB dialect. Exposed for tests and
// logging.
func ToSQL(e drops.Expression) (sql string, args []any) {
	return drops.StringWithDialect(Dialect, e)
}
