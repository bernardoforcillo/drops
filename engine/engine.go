// Package engine is the part of query generation that does not depend on
// which database the query is for.
//
// A dialect package knows its own syntax: how an identifier is quoted,
// what a placeholder looks like, which clauses exist. What makes a
// statement fast is mostly not syntax. Seeking to a page boundary
// instead of scanning up to it, reading n rows per parent instead of
// all of them, not rendering a predicate twice to learn its shape: each
// is one idea, and written once per dialect it is correct in one and
// slow in the others.
//
// So the idea lives here, over [drops.Expression] and nothing else, and
// the dialect passes in what it knows:
//
//   - [Seek] builds the keyset ("after this cursor") predicate, in the
//     form the target's planner can use, chosen by [Capabilities].
//   - [PerKeyLateral] and [PerKeyWindow] cap rows per parent key.
//   - [PadKeys] keeps the number of distinct statements small for
//     servers and drivers that cache by statement text.
//   - [Node], [And], [Or] and [Escapes] are the expression tree, and the
//     bracketing rule that stops a caller's fragment from re-associating
//     with the predicate beside it.
//
// The dialect packages in this module are built on it. A dialect of your
// own needs a [drops.Dialect] for quoting and placeholders, a
// Capabilities value, and nothing registered anywhere:
//
//	guard := engine.Seek([]engine.SeekKey{
//	    {Col: createdAt, Value: last.CreatedAt},
//	    {Col: id, Value: last.ID},
//	}, engine.Capabilities{RowSeek: true})
//	sql, args := drops.StringWithDialect(myDialect, guard)
//
// # What is not here
//
// Nothing here executes, and nothing here resolves a request-scoped
// filter: a Node built by this package is opaque to a dialect's tenant
// scoping. Statements handed in must already be resolved.
package engine

// Capabilities is what the target's planner can do with a shape of SQL.
// It is about plans, not grammar: a database may accept a form and still
// read the whole table to answer it.
//
// The zero value is safe everywhere. It claims nothing, and gets the
// form that works on any planner able to use a plain range.
type Capabilities struct {
	// RowSeek says a row comparison, (a, b) > (1, 2), positions an
	// index scan. True of PostgreSQL and SQLite. MariaDB accepts the
	// syntax and scans the index from the start.
	RowSeek bool

	// DisjunctionSeek says the planner derives the ranges out of
	// a > 1 OR (a = 1 AND b > 2) unaided. True of MySQL and MariaDB,
	// whose range optimiser merges them, and of ClickHouse, whose
	// primary-key analysis evaluates AND and OR over granules.
	DisjunctionSeek bool
}
