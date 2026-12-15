package duckdb

import (
	"github.com/bernardoforcillo/drops"
)

// Operands. Every operator below takes `any` on each side: an
// Expression (a column, a function call, a subquery) renders itself,
// and anything else is bound as a parameter. A string is a VALUE here,
// never SQL text — the opposite of drops.SQL, where a string is text —
// because these are comparisons and a comparison's right-hand side is
// almost always data.

func operand(v any) drops.Expression {
	switch e := v.(type) {
	case drops.Expression:
		return e
	default:
		return drops.Param{Value: v}
	}
}

// binOp renders (left op right).
func binOp(left any, op string, right any) drops.Expression {
	l, r := operand(left), operand(right)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteByte('(')
		writeOperand(b, l)
		b.WriteByte(' ')
		b.WriteString(op)
		b.WriteByte(' ')
		writeOperand(b, r)
		b.WriteByte(')')
	})
}

// writeOperand writes e, parenthesising a SELECT so it is a scalar
// subquery rather than a syntax error.
func writeOperand(b *drops.Builder, e drops.Expression) {
	if _, ok := e.(*SelectBuilder); ok {
		b.WriteByte('(')
		e.WriteSQL(b)
		b.WriteByte(')')
		return
	}
	e.WriteSQL(b)
}

// Eq and its siblings are the untyped comparisons, for operands that
// are not a typed column — a function call, a column of another type,
// a subquery.
func Eq(left, right any) drops.Expression  { return binOp(left, "=", right) }
func Ne(left, right any) drops.Expression  { return binOp(left, "<>", right) }
func Gt(left, right any) drops.Expression  { return binOp(left, ">", right) }
func Gte(left, right any) drops.Expression { return binOp(left, ">=", right) }
func Lt(left, right any) drops.Expression  { return binOp(left, "<", right) }
func Lte(left, right any) drops.Expression { return binOp(left, "<=", right) }

// IsDistinctFrom is the NULL-safe inequality: NULL IS DISTINCT FROM 1
// is true where NULL <> 1 is NULL.
func IsDistinctFrom(left, right any) drops.Expression { return binOp(left, "IS DISTINCT FROM", right) }

// IsNotDistinctFrom is the NULL-safe equality.
func IsNotDistinctFrom(left, right any) drops.Expression {
	return binOp(left, "IS NOT DISTINCT FROM", right)
}

// Like is case-sensitive pattern matching; ILike is the
// case-insensitive form DuckDB shares with PostgreSQL.
func Like(left, pattern any) drops.Expression     { return binOp(left, "LIKE", pattern) }
func NotLike(left, pattern any) drops.Expression  { return binOp(left, "NOT LIKE", pattern) }
func ILike(left, pattern any) drops.Expression    { return binOp(left, "ILIKE", pattern) }
func NotILike(left, pattern any) drops.Expression { return binOp(left, "NOT ILIKE", pattern) }

// Glob matches a Unix shell pattern (* ? [...]).
func Glob(left, pattern any) drops.Expression { return binOp(left, "GLOB", pattern) }

// SimilarTo matches a SQL regular expression against the whole string.
func SimilarTo(left, pattern any) drops.Expression { return binOp(left, "SIMILAR TO", pattern) }

// RegexpMatches reports whether pattern matches anywhere in s — DuckDB's
// regexp_matches, which uses RE2 syntax.
func RegexpMatches(s, pattern any) drops.Expression { return Func("regexp_matches", s, pattern) }

// And joins predicates with AND. Nil predicates are dropped; none at
// all renders TRUE.
func And(preds ...drops.Expression) drops.Expression { return boolChain(" AND ", "TRUE", preds) }

// Or joins predicates with OR. Nil predicates are dropped; none at all
// renders FALSE.
func Or(preds ...drops.Expression) drops.Expression { return boolChain(" OR ", "FALSE", preds) }

func boolChain(sep, empty string, preds []drops.Expression) drops.Expression {
	ps := dropNil(preds)
	return drops.ExprFunc(func(b *drops.Builder) {
		switch len(ps) {
		case 0:
			b.WriteString(empty)
			return
		case 1:
			ps[0].WriteSQL(b)
			return
		}
		b.WriteByte('(')
		for i, p := range ps {
			if i > 0 {
				b.WriteString(sep)
			}
			p.WriteSQL(b)
		}
		b.WriteByte(')')
	})
}

func dropNil(preds []drops.Expression) []drops.Expression {
	out := make([]drops.Expression, 0, len(preds))
	for _, p := range preds {
		if p != nil {
			out = append(out, p)
		}
	}
	return out
}

// Not negates a predicate.
func Not(p drops.Expression) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("(NOT ")
		p.WriteSQL(b)
		b.WriteByte(')')
	})
}

// In renders left IN (...). The values may be bound values or
// expressions; a single *SelectBuilder renders as IN (subquery). An
// empty list matches nothing and renders FALSE.
func In(left any, values ...any) drops.Expression { return inExpr(left, "IN", "FALSE", values) }

// NotIn renders left NOT IN (...). An empty list excludes nothing and
// renders TRUE.
//
// The usual NOT IN caution holds: a NULL among the values makes the
// predicate NULL for every row that is not in the list, so nothing
// matches.
func NotIn(left any, values ...any) drops.Expression { return inExpr(left, "NOT IN", "TRUE", values) }

func inExpr(left any, op, empty string, values []any) drops.Expression {
	l := operand(left)
	vs := make([]drops.Expression, len(values))
	for i, v := range values {
		vs[i] = operand(v)
	}
	return drops.ExprFunc(func(b *drops.Builder) {
		if len(vs) == 0 {
			b.WriteString(empty)
			return
		}
		b.WriteByte('(')
		writeOperand(b, l)
		b.WriteByte(' ')
		b.WriteString(op)
		b.WriteString(" (")
		b.AppendList(", ", vs)
		b.WriteString("))")
	})
}

// IsNull and IsNotNull test an operand for NULL.
func IsNull(e any) drops.Expression    { return postfix(e, " IS NULL") }
func IsNotNull(e any) drops.Expression { return postfix(e, " IS NOT NULL") }

func postfix(v any, s string) drops.Expression {
	e := operand(v)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteByte('(')
		writeOperand(b, e)
		b.WriteString(s)
		b.WriteByte(')')
	})
}

// Between renders (left BETWEEN low AND high), inclusive at both ends.
func Between(left, low, high any) drops.Expression { return between(left, "BETWEEN", low, high) }

// NotBetween renders (left NOT BETWEEN low AND high).
func NotBetween(left, low, high any) drops.Expression { return between(left, "NOT BETWEEN", low, high) }

func between(left any, op string, low, high any) drops.Expression {
	l, lo, hi := operand(left), operand(low), operand(high)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteByte('(')
		writeOperand(b, l)
		b.WriteByte(' ')
		b.WriteString(op)
		b.WriteByte(' ')
		writeOperand(b, lo)
		b.WriteString(" AND ")
		writeOperand(b, hi)
		b.WriteByte(')')
	})
}

// Exists renders EXISTS (subquery).
func Exists(sub *SelectBuilder) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("EXISTS (")
		sub.WriteSQL(b)
		b.WriteByte(')')
	})
}

// NotExists renders NOT EXISTS (subquery).
func NotExists(sub *SelectBuilder) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("NOT EXISTS (")
		sub.WriteSQL(b)
		b.WriteByte(')')
	})
}

// Plus, Minus, Mul, Div and Mod are arithmetic. Div is DuckDB's "/", which is
// floating-point division even between integers — 7 / 2 is 3.5. IntDiv
// is the integer division "//".
func Plus(left, right any) drops.Expression  { return binOp(left, "+", right) }
func Minus(left, right any) drops.Expression { return binOp(left, "-", right) }
func Mul(left, right any) drops.Expression   { return binOp(left, "*", right) }
func Div(left, right any) drops.Expression   { return binOp(left, "/", right) }
func IntDiv(left, right any) drops.Expression {
	return binOp(left, "//", right)
}
func Mod(left, right any) drops.Expression { return binOp(left, "%", right) }

// Concat is string concatenation, "||".
func Concat(left, right any) drops.Expression { return binOp(left, "||", right) }

// Cast renders CAST(e AS typeSQL). typeSQL is SQL text.
func Cast(e any, typeSQL string) drops.Expression {
	x := operand(e)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("CAST(")
		writeOperand(b, x)
		b.WriteString(" AS ")
		b.WriteString(typeSQL)
		b.WriteByte(')')
	})
}

// TryCast renders TRY_CAST(e AS typeSQL), which yields NULL rather than
// an error for a value that does not convert.
func TryCast(e any, typeSQL string) drops.Expression {
	x := operand(e)
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString("TRY_CAST(")
		writeOperand(b, x)
		b.WriteString(" AS ")
		b.WriteString(typeSQL)
		b.WriteByte(')')
	})
}

// aliasExpr renders e AS "alias".
func aliasExpr(e drops.Expression, alias string) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		writeOperand(b, e)
		b.WriteString(" AS ")
		b.WriteIdent(alias)
	})
}

// As aliases any expression in a SELECT projection.
func As(e drops.Expression, alias string) drops.Expression { return aliasExpr(e, alias) }

// Case builds a searched CASE expression:
//
//	duckdb.Case().When(Score.Gte(90), "A").When(Score.Gte(80), "B").Else("C")
type CaseExpr struct {
	whens []caseWhen
	els   drops.Expression
}

type caseWhen struct{ cond, then drops.Expression }

// Case begins a CASE expression.
func Case() *CaseExpr { return &CaseExpr{} }

// When adds a WHEN cond THEN then arm. then is an operand: an
// Expression renders itself, anything else binds.
func (c *CaseExpr) When(cond drops.Expression, then any) *CaseExpr {
	c.whens = append(c.whens, caseWhen{cond, operand(then)})
	return c
}

// Else sets the ELSE arm.
func (c *CaseExpr) Else(v any) *CaseExpr { c.els = operand(v); return c }

// WriteSQL implements drops.Expression.
func (c *CaseExpr) WriteSQL(b *drops.Builder) {
	b.WriteString("CASE")
	for _, w := range c.whens {
		b.WriteString(" WHEN ")
		w.cond.WriteSQL(b)
		b.WriteString(" THEN ")
		writeOperand(b, w.then)
	}
	if c.els != nil {
		b.WriteString(" ELSE ")
		writeOperand(b, c.els)
	}
	b.WriteString(" END")
}
