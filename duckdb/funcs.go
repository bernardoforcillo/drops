package duckdb

import (
	"strconv"

	"github.com/bernardoforcillo/drops"
)

// Arguments DuckDB requires to be constant at bind time — a quantile,
// a date part, a window offset — are written as literals rather than
// bound: a prepared statement's parameter is not a constant to the
// binder, and the function refuses it.
func strLit(s string) drops.Expression    { return drops.Raw(quoteLiteral(s)) }
func intLit(n int) drops.Expression       { return drops.Raw(strconv.Itoa(n)) }
func floatLit(f float64) drops.Expression { return drops.Raw(strconv.FormatFloat(f, 'g', -1, 64)) }

// Func renders name(args...). Each argument is an operand: an
// Expression renders itself, anything else binds. name is SQL text —
// never build it from input.
func Func(name string, args ...any) drops.Expression {
	ops := make([]drops.Expression, len(args))
	for i, a := range args {
		ops[i] = operand(a)
	}
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString(name)
		b.WriteByte('(')
		for i, o := range ops {
			if i > 0 {
				b.WriteString(", ")
			}
			writeOperand(b, o)
		}
		b.WriteByte(')')
	})
}

// Aggregates.
func Count(e drops.Expression) drops.Expression { return Func("count", e) }
func CountAll() drops.Expression                { return drops.Raw("count(*)") }
func Sum(e drops.Expression) drops.Expression   { return Func("sum", e) }
func Avg(e drops.Expression) drops.Expression   { return Func("avg", e) }
func Min(e drops.Expression) drops.Expression   { return Func("min", e) }
func Max(e drops.Expression) drops.Expression   { return Func("max", e) }

// CountDistinct renders count(DISTINCT e).
func CountDistinct(e drops.Expression) drops.Expression { return distinctAgg("count", e) }

// SumDistinct renders sum(DISTINCT e).
func SumDistinct(e drops.Expression) drops.Expression { return distinctAgg("sum", e) }

func distinctAgg(name string, e drops.Expression) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		b.WriteString(name)
		b.WriteString("(DISTINCT ")
		e.WriteSQL(b)
		b.WriteByte(')')
	})
}

// ApproxCountDistinct is DuckDB's HyperLogLog distinct count — the
// cheap answer to "about how many" over a large table.
func ApproxCountDistinct(e drops.Expression) drops.Expression {
	return Func("approx_count_distinct", e)
}

// Median renders median(e), the 0.5 quantile.
func Median(e drops.Expression) drops.Expression { return Func("median", e) }

// QuantileCont renders quantile_cont(e, q): the interpolated q-quantile.
func QuantileCont(e drops.Expression, q float64) drops.Expression {
	return Func("quantile_cont", e, floatLit(q))
}

// QuantileDisc renders quantile_disc(e, q): the q-quantile taken from
// the values themselves.
func QuantileDisc(e drops.Expression, q float64) drops.Expression {
	return Func("quantile_disc", e, floatLit(q))
}

// ArgMax renders arg_max(arg, val): the arg of the row with the
// largest val. ArgMin is the converse.
func ArgMax(arg, val drops.Expression) drops.Expression { return Func("arg_max", arg, val) }
func ArgMin(arg, val drops.Expression) drops.Expression { return Func("arg_min", arg, val) }

// StringAgg renders string_agg(e, sep).
func StringAgg(e drops.Expression, sep string) drops.Expression {
	return Func("string_agg", e, strLit(sep))
}

// ListAgg renders list(e): the group's values as a LIST, which DuckDB's
// Go driver reads as []any.
func ListAgg(e drops.Expression) drops.Expression { return Func("list", e) }

// BoolAnd and BoolOr aggregate booleans.
func BoolAnd(e drops.Expression) drops.Expression { return Func("bool_and", e) }
func BoolOr(e drops.Expression) drops.Expression  { return Func("bool_or", e) }

// Filter restricts an aggregate to the rows pred accepts:
//
//	duckdb.Filter(duckdb.CountAll(), Status.Eq("paid")) // count(*) FILTER (WHERE ...)
func Filter(agg, pred drops.Expression) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		agg.WriteSQL(b)
		b.WriteString(" FILTER (WHERE ")
		pred.WriteSQL(b)
		b.WriteByte(')')
	})
}

// Scalar functions.
func Lower(e any) drops.Expression             { return Func("lower", e) }
func Upper(e any) drops.Expression             { return Func("upper", e) }
func Length(e any) drops.Expression            { return Func("length", e) }
func Trim(e any) drops.Expression              { return Func("trim", e) }
func Abs(e any) drops.Expression               { return Func("abs", e) }
func Round(e any, digits int) drops.Expression { return Func("round", e, intLit(digits)) }
func Coalesce(args ...any) drops.Expression    { return Func("coalesce", args...) }
func NullIf(a, b any) drops.Expression         { return Func("nullif", a, b) }
func Greatest(args ...any) drops.Expression    { return Func("greatest", args...) }
func Least(args ...any) drops.Expression       { return Func("least", args...) }

// Now renders now(), the start of the current transaction.
func Now() drops.Expression { return drops.Raw("now()") }

// DateTrunc renders date_trunc(part, e) — part is one of 'year',
// 'month', 'day', 'hour' and so on, written as a literal.
func DateTrunc(part string, e any) drops.Expression { return Func("date_trunc", strLit(part), e) }

// DatePart renders date_part(part, e).
func DatePart(part string, e any) drops.Expression { return Func("date_part", strLit(part), e) }

// TimeBucket renders time_bucket(INTERVAL 'width', e) — width is an
// interval such as "15 minutes", written as a literal.
func TimeBucket(width string, e any) drops.Expression {
	return Func("time_bucket", drops.Raw("INTERVAL "+quoteLiteral(width)), e)
}

// WindowSpec is the OVER (...) clause of a window function.
type WindowSpec struct {
	partition []drops.Expression
	order     []drops.Expression
	frame     string
}

// Window begins an empty window specification.
func Window() *WindowSpec { return &WindowSpec{} }

// PartitionBy sets PARTITION BY.
func (w *WindowSpec) PartitionBy(exprs ...drops.Expression) *WindowSpec {
	w.partition = append(w.partition, exprs...)
	return w
}

// OrderBy sets the window's ORDER BY.
func (w *WindowSpec) OrderBy(exprs ...drops.Expression) *WindowSpec {
	w.order = append(w.order, exprs...)
	return w
}

// Frame sets the frame clause verbatim, e.g.
// "ROWS BETWEEN 6 PRECEDING AND CURRENT ROW". It is SQL text.
func (w *WindowSpec) Frame(sql string) *WindowSpec { w.frame = sql; return w }

func (w *WindowSpec) write(b *drops.Builder) {
	b.WriteByte('(')
	sep := ""
	if len(w.partition) > 0 {
		b.WriteString("PARTITION BY ")
		b.AppendList(", ", w.partition)
		sep = " "
	}
	if len(w.order) > 0 {
		b.WriteString(sep)
		b.WriteString("ORDER BY ")
		b.AppendList(", ", w.order)
		sep = " "
	}
	if w.frame != "" {
		b.WriteString(sep)
		b.WriteString(w.frame)
	}
	b.WriteByte(')')
}

// Over applies a window to fn:
//
//	duckdb.Over(duckdb.RowNumber(), duckdb.Window().PartitionBy(UserID).OrderBy(Created.Desc()))
func Over(fn drops.Expression, w *WindowSpec) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		fn.WriteSQL(b)
		b.WriteString(" OVER ")
		if w == nil {
			b.WriteString("()")
			return
		}
		w.write(b)
	})
}

// Window functions.
func RowNumber() drops.Expression { return drops.Raw("row_number()") }
func Rank() drops.Expression      { return drops.Raw("rank()") }
func DenseRank() drops.Expression { return drops.Raw("dense_rank()") }

// Lag and Lead read a value offset rows before or after the current
// one within the window.
func Lag(e drops.Expression, offset int) drops.Expression  { return Func("lag", e, intLit(offset)) }
func Lead(e drops.Expression, offset int) drops.Expression { return Func("lead", e, intLit(offset)) }
