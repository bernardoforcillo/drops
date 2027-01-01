package engine_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/engine"
)

type col string

func (c col) WriteSQL(b *drops.Builder) { b.WriteString(string(c)) }

func (c col) SQLAtom() drops.Expression { return c }

// impostor embeds a column, and so inherits its SQLAtom, but renders as
// something that is not one term.
type impostor struct{ col }

func (impostor) WriteSQL(b *drops.Builder) { b.WriteString("a OR b") }

func TestSeekForms(t *testing.T) {
	row := engine.Capabilities{RowSeek: true}
	or := engine.Capabilities{DisjunctionSeek: true}
	a := engine.SeekKey{Col: col("a"), Value: 1}
	b := engine.SeekKey{Col: col("b"), Value: 2}
	bDesc := b
	bDesc.Desc = true
	aNullsLast := a
	aNullsLast.Nullable = true
	aNullsFirst := aNullsLast
	aNullsFirst.NullsFirst = true
	aAtNull := aNullsLast
	aAtNull.Value = nil
	aAtNullFirst := aNullsFirst
	aAtNullFirst.Value = nil

	expansion := "((a > $1) OR ((a = $2) AND (b > $3)))"
	for name, tc := range map[string]struct {
		keys []engine.SeekKey
		caps engine.Capabilities
		want string
	}{
		"single key":            {[]engine.SeekKey{a}, row, "(a > $1)"},
		"row":                   {[]engine.SeekKey{a, b}, row, "((a, b) > ($1, $2))"},
		"disjunction":           {[]engine.SeekKey{a, b}, or, expansion},
		"no capability":         {[]engine.SeekKey{a, b}, engine.Capabilities{}, "((a >= $1) AND ((a > $2) OR ((a = $3) AND (b > $4))))"},
		"mixed directions":      {[]engine.SeekKey{a, bDesc}, row, "((a >= $1) AND ((a > $2) OR ((a = $3) AND (b < $4))))"},
		"nulls behind":          {[]engine.SeekKey{aNullsFirst, b}, row, "((a, b) > ($1, $2))"},
		"nulls ahead":           {[]engine.SeekKey{aNullsLast, b}, row, "(((a > $1) OR (a IS NULL)) OR ((a = $2) AND (b > $3)))"},
		"standing on last null": {[]engine.SeekKey{aAtNull, b}, row, "((a IS NULL) AND (b > $1))"},
		"standing on 1st null":  {[]engine.SeekKey{aAtNullFirst, b}, row, "((a IS NOT NULL) OR ((a IS NULL) AND (b > $1)))"},
	} {
		if got, _ := drops.String(engine.Seek(tc.keys, tc.caps)); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
	if got := engine.Seek([]engine.SeekKey{aAtNull}, row); got != nil {
		t.Errorf("nothing follows the last NULL, got %v", got)
	}
}

// Reading a node instead of rendering it is only an optimisation if the
// two agree. Everything the shortcut accepts has to be something the
// rendered text would have been accepted as, so each case is asked both
// as a node and as the same text in a Raw, which is always rendered.
func TestEscapesAgreesWithTheRenderedText(t *testing.T) {
	x := col("x")
	node := func(parts []string, ops ...drops.Expression) drops.Expression {
		return &engine.Node{Parts: parts, Operands: ops}
	}
	for _, e := range []drops.Expression{
		engine.Infix(x, "=", 1),
		engine.Postfix(x, "IS NULL"),
		engine.Or(engine.Infix(x, "=", 1), engine.Infix(x, "=", 2)),
		engine.Not(engine.Infix(x, "=", 1)),
		engine.Infix(drops.Raw("a) OR (b"), "=", 1),
		engine.Infix(drops.Raw("a OR b"), "=", 1),
		engine.Infix(impostor{"x"}, "=", 1),
		engine.Infix(x, "; --", 1),
		node([]string{"f(", ")"}, x),
		node([]string{"(", ") OR (", ")"}, x, x),
		node([]string{"", " OR ", ""}, x, x),
		node([]string{"(", ""}, x),
		node([]string{"(", ") -- "}, x),
		node([]string{"('", ")"}, x),
		node([]string{"(", "))"}, x),
		drops.Raw("a AND b"),
		drops.Raw("(a AND b)"),
		impostor{"x"},
		x,
	} {
		sql, _ := drops.String(e)
		if got, want := engine.Escapes(e), engine.Escapes(drops.Raw(sql)); got != want {
			t.Errorf("Escapes(%s) = %v as a node and %v as text", sql, got, want)
		}
	}
	// The one that matters: an inherited promise is not taken.
	if got, _ := drops.String(engine.And(impostor{"x"}, engine.Infix(x, "=", 1))); got != "((a OR b) AND (x = $1))" {
		t.Errorf("a type embedding a column escaped its brackets: %s", got)
	}
}

func TestPadKeys(t *testing.T) {
	seen := map[int]bool{}
	for n := 0; n <= 5000; n++ {
		keys := make([]any, n)
		for i := range keys {
			keys[i] = i
		}
		got := engine.PadKeys(keys, nil)
		if !reflect.DeepEqual(got[:n], keys) {
			t.Fatalf("n=%d: the keys themselves changed", n)
		}
		for _, v := range got[n:] {
			if v != nil {
				t.Fatalf("n=%d: padded with %v", n, v)
			}
		}
		if n > 0 && n <= 4096 {
			seen[len(got)] = true
		} else if len(got) != n {
			t.Fatalf("n=%d padded to %d", n, len(got))
		}
	}
	if len(seen) != 13 {
		t.Errorf("want 13 lengths for 1..4096, got %d", len(seen))
	}
}

func TestPerKey(t *testing.T) {
	inner := drops.Raw("SELECT 1")
	got, args := drops.String(engine.PerKeyLateral([]any{7, 8}, "bigint", inner))
	want := "SELECT _ranked.* FROM (VALUES (CAST($1 AS bigint)), ($2)) AS _keys (_key) CROSS JOIN LATERAL (SELECT 1) AS _ranked"
	if got != want || len(args) != 2 {
		t.Errorf("got  %s %v\nwant %s", got, args, want)
	}
	rn := engine.RowNumber(col("fk"), []drops.Expression{col("a"), col("b")})
	got, args = drops.String(engine.PerKeyWindow(rn, 2, 3))
	want = "SELECT * FROM (ROW_NUMBER() OVER (PARTITION BY fk ORDER BY a, b) AS _rn) AS _ranked WHERE _rn > $1 AND _rn <= $2 ORDER BY _rn"
	if got != want || !reflect.DeepEqual(args, []any{2, 5}) {
		t.Errorf("got  %s %v\nwant %s", got, args, want)
	}
}

type bracketDialect struct{}

func (bracketDialect) Placeholder(n int) string { return fmt.Sprintf("@p%d", n) }

func (bracketDialect) QuoteIdent(s string) string { return "[" + s + "]" }

func (bracketDialect) Name() string { return "bracket" }

func (bracketDialect) SupportsReturning() bool { return false }

// A dialect this module has never heard of gets the same engine.
func ExampleSeek() {
	ident := func(name string) drops.Expression {
		return drops.ExprFunc(func(b *drops.Builder) { b.WriteIdent(name) })
	}
	sql, args := drops.StringWithDialect(bracketDialect{}, engine.Seek([]engine.SeekKey{
		{Col: ident("created"), Value: "2026-01-02", Desc: true},
		{Col: ident("id"), Value: 42, Desc: true},
	}, engine.Capabilities{RowSeek: true}))
	fmt.Println(sql, args)
	// Output: (([created], [id]) < (@p1, @p2)) [2026-01-02 42]
}
