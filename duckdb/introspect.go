package duckdb

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Introspect reads the live schema of the current database into a
// Snapshot: the tables, sequences and enum types of the named schemas
// (DefaultSchema when none are given), with their columns, constraints
// and explicitly created indexes.
//
// It reads DuckDB's own catalogue functions — duckdb_tables(),
// duckdb_columns(), duckdb_constraints(), duckdb_indexes(),
// duckdb_sequences(), duckdb_types() — restricted to
// current_database(), so a database ATTACHed beside the main one is
// not mistaken for part of it.
func Introspect(ctx context.Context, db *DB, schemas ...string) (*Snapshot, error) {
	if len(schemas) == 0 {
		schemas = []string{DefaultSchema}
	}
	in := make([]string, len(schemas))
	for i, s := range schemas {
		in[i] = quoteLiteral(s)
	}
	scope := "database_name = current_database() AND schema_name IN (" + strings.Join(in, ", ") + ")"
	snap := EmptySnapshot()

	tables, err := queryRows(ctx, db, "SELECT schema_name, table_name FROM duckdb_tables() WHERE "+scope+
		" AND NOT internal AND NOT temporary ORDER BY schema_name, table_name")
	if err != nil {
		return nil, fmt.Errorf("drops/duckdb: introspect tables: %w", err)
	}
	for _, r := range tables {
		ts := &TableSnapshot{Schema: asString(r[0]), Name: asString(r[1])}
		snap.Tables[tableKey(ts.Schema, ts.Name)] = ts
	}

	cols, err := queryRows(ctx, db, "SELECT schema_name, table_name, column_name, data_type, is_nullable, column_default "+
		"FROM duckdb_columns() WHERE "+scope+" AND NOT internal ORDER BY schema_name, table_name, column_index")
	if err != nil {
		return nil, fmt.Errorf("drops/duckdb: introspect columns: %w", err)
	}
	for _, r := range cols {
		ts := snap.Tables[tableKey(asString(r[0]), asString(r[1]))]
		if ts == nil {
			continue // a view's columns
		}
		cs := &ColumnSnapshot{Name: asString(r[2]), Type: normaliseType(asString(r[3])), NotNull: !asBool(r[4])}
		if r[5] != nil {
			d := normaliseExpr(asString(r[5]))
			cs.Default = &d
		}
		ts.Columns = append(ts.Columns, cs)
	}

	// The list columns are flattened with a separator no identifier is
	// likely to hold, so a driver that cannot scan a LIST — and the
	// drops.Driver contract promises nothing about one — still reads
	// them.
	cons, err := queryRows(ctx, db, "SELECT schema_name, table_name, constraint_type, expression, "+
		"array_to_string(constraint_column_names, chr(31)), referenced_table, "+
		"array_to_string(referenced_column_names, chr(31)) "+
		"FROM duckdb_constraints() WHERE "+scope+" AND constraint_type IN ('PRIMARY KEY', 'UNIQUE', 'CHECK', 'FOREIGN KEY') "+
		"ORDER BY schema_name, table_name, constraint_index")
	if err != nil {
		return nil, fmt.Errorf("drops/duckdb: introspect constraints: %w", err)
	}
	for _, r := range cons {
		schema := asString(r[0])
		ts := snap.Tables[tableKey(schema, asString(r[1]))]
		if ts == nil {
			continue
		}
		cols := splitList(asString(r[4]))
		switch asString(r[2]) {
		case "PRIMARY KEY":
			ts.PrimaryKey = cols
		case "UNIQUE":
			ts.Uniques = append(ts.Uniques, cols)
		case "CHECK":
			ts.Checks = append(ts.Checks, normaliseCheck(asString(r[3])))
		case "FOREIGN KEY":
			// duckdb_constraints names the referenced table but not its
			// schema; DuckDB only lets a foreign key reference a table
			// in the same schema, so the referencing table's is it.
			ts.ForeignKeys = append(ts.ForeignKeys, &ForeignKeySnapshot{
				Columns: cols, RefSchema: schema, RefTable: asString(r[5]), RefColumns: splitList(asString(r[6])),
			})
		}
	}

	idx, err := queryRows(ctx, db, "SELECT schema_name, table_name, index_name, is_unique, expressions "+
		"FROM duckdb_indexes() WHERE "+scope+" ORDER BY schema_name, table_name, index_name")
	if err != nil {
		return nil, fmt.Errorf("drops/duckdb: introspect indexes: %w", err)
	}
	for _, r := range idx {
		ts := snap.Tables[tableKey(asString(r[0]), asString(r[1]))]
		if ts == nil {
			continue
		}
		if ts.Indexes == nil {
			ts.Indexes = map[string]*IndexSnapshot{}
		}
		name := asString(r[2])
		ts.Indexes[name] = &IndexSnapshot{Name: name, Unique: asBool(r[3]), Columns: parseIndexExpressions(asString(r[4]))}
	}

	seqs, err := queryRows(ctx, db, "SELECT schema_name, sequence_name, increment_by FROM duckdb_sequences() WHERE "+
		scope+" AND NOT temporary ORDER BY schema_name, sequence_name")
	if err != nil {
		return nil, fmt.Errorf("drops/duckdb: introspect sequences: %w", err)
	}
	for _, r := range seqs {
		s := &SequenceSnapshot{Schema: asString(r[0]), Name: asString(r[1]), Increment: asInt64(r[2])}
		snap.Sequences[tableKey(s.Schema, s.Name)] = s
	}

	enums, err := queryRows(ctx, db, "SELECT type_name FROM duckdb_types() WHERE "+scope+
		" AND logical_type = 'ENUM' AND NOT internal ORDER BY type_name")
	if err != nil {
		return nil, fmt.Errorf("drops/duckdb: introspect enum types: %w", err)
	}
	for _, r := range enums {
		name := asString(r[0])
		labels, err := queryRows(ctx, db, "SELECT array_to_string(enum_range(NULL::"+quoteTypeName(name)+"), chr(31))")
		if err != nil {
			return nil, fmt.Errorf("drops/duckdb: introspect enum %q: %w", name, err)
		}
		e := &EnumSnapshot{Name: name}
		if len(labels) == 1 {
			e.Labels = splitList(asString(labels[0][0]))
		}
		snap.Enums[name] = e
	}

	for _, ts := range snap.Tables {
		ts.normalise()
	}
	return snap, nil
}

// queryRows runs sql and returns every row as a slice of driver values.
func queryRows(ctx context.Context, db *DB, sql string) ([][]any, error) {
	rows, err := db.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, vals)
	}
	return out, rows.Err()
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x1f")
}

// parseIndexExpressions reads the column list out of duckdb_indexes'
// expressions column, which renders as ['"we ird"', b]: a bracketed
// list whose plain identifiers are bare and whose quoted ones are
// wrapped again in single quotes.
func parseIndexExpressions(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	var out []string
	for _, part := range splitTopLevel(s) {
		p := strings.TrimSpace(part)
		if len(p) >= 2 && p[0] == '\'' && p[len(p)-1] == '\'' {
			p = strings.ReplaceAll(p[1:len(p)-1], "''", "'")
		}
		if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
			p = strings.ReplaceAll(p[1:len(p)-1], `""`, `"`)
		}
		out = append(out, p)
	}
	return out
}

// splitTopLevel splits on commas outside quotes and parentheses.
func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if strings.TrimSpace(s[start:]) != "" {
		out = append(out, s[start:])
	}
	return out
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}

func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int64:
		return x != 0
	case string:
		b, _ := strconv.ParseBool(x)
		return b
	}
	return false
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case int:
		return int64(x)
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	case []byte:
		n, _ := strconv.ParseInt(string(x), 10, 64)
		return n
	}
	return 0
}
