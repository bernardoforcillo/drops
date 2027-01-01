package engine

import (
	"reflect"
	"testing"
)

func TestTablesIn(t *testing.T) {
	for sql, want := range map[string][]string{
		`SELECT 1`: nil,
		`SELECT "o"."id" FROM "shop"."orders" AS "o" WHERE ("o"."id" = $1)`:             {"orders"},
		"SELECT `a` FROM `db`.`x` INNER JOIN `y` ON (`x`.`a` = `y`.`a`), `z`":           {"x", "y", "z"},
		`SELECT a, b FROM "x" ORDER BY a, b`:                                            {"x"},
		`SELECT (SELECT count(*) FROM "b") FROM "a" WHERE EXISTS (SELECT 1 FROM "c")`:   {"b", "a", "c"},
		`SELECT count(*) FROM (SELECT * FROM "x" LIMIT 3) AS n, "y"`:                    {"x", "y"},
		`WITH "orders" AS (SELECT * FROM "orders") SELECT * FROM "orders"`:              {"orders"},
		`SELECT * FROM "a" UNION ALL SELECT * FROM "b"`:                                 {"a", "b"},
		`SELECT extract(year FROM "t"."at"), a IS DISTINCT FROM b FROM "t"`:             {"t"},
		`SELECT * FROM ("a" JOIN "b" ON true) JOIN LATERAL (SELECT * FROM "c") ON true`: {"a", "b", "c"},
		`SELECT 'FROM nowhere, it''s' FROM "a b"`:                                       {"a b"},
		`SELECT * FROM Orders`:                                {"Orders", "orders"},
		`SELECT * FROM "a" CROSS JOIN unnest($1) AS u, "b"`:   {"a", "b"},
		`SELECT * FROM "e" ARRAY JOIN tags`:                   {"e"},
		`FROM "a" SELECT x`:                                   {"a"},
		`SELECT * FROM (VALUES (1, 2)) AS v JOIN "a" ON true`: {"a"},
	} {
		got, ok := TablesIn(sql)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s\ngot %q, %v; want %q", sql, got, ok, want)
		}
	}
	for _, sql := range []string{
		`SELECT * FROM read_csv('x.csv')`,
		`SELECT * FROM 'x.parquet'`,
		`SELECT * FROM "a" -- , "b"`,
		`SELECT * FROM "a" /* x */`,
		`SELECT 'it\'s' FROM "a"`,
		`SELECT $$ x $$ FROM "a"`,
		`TABLE "a"`,
		`SELECT * FROM "a`,
		`SELECT * FROM`,
		`SELECT * FROM "a")`,
	} {
		if got, ok := TablesIn(sql); ok {
			t.Errorf("%s: got %q, want a refusal", sql, got)
		}
	}
}

func FuzzTablesIn(f *testing.F) {
	f.Add(`SELECT * FROM "a", (SELECT 1 FROM b.c) x`)
	f.Fuzz(func(_ *testing.T, sql string) { TablesIn(sql) })
}
