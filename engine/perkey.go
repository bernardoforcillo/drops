package engine

import (
	"math/bits"
	"reflect"
	"strings"

	"github.com/bernardoforcillo/drops"
)

// Rows-per-parent: "the latest three posts of each of these authors".
//
// There are three ways to write it and none is always right, so the
// choice is the caller's.
//
// [PerKeyLateral] runs the child query once per key. With an index
// whose first column is the key, each run is a short index read and the
// cost follows the rows returned. Without one, each run is a scan of the
// whole child table, once per parent.
//
// [PerKeyUnion] does the same where there is no LATERAL, with one branch
// per key. It needs the index as much.
//
// [PerKeyWindow] reads every child of every key, numbers them and keeps
// the first few. Its cost follows the rows that exist, whatever the
// indexes.

// PerKeyColumn is the reference to the current key that a query built
// for [PerKeyLateral] compares its key column with.
const PerKeyColumn = drops.Raw("_keys._key")

// PerKeyLateral renders inner once for each key:
//
//	SELECT _ranked.* FROM (VALUES (CAST(? AS type)), (?)) AS _keys (_key)
//	CROSS JOIN LATERAL (<inner>) AS _ranked
//
// inner restricts its key column to [PerKeyColumn] and carries its own
// ORDER BY and LIMIT. keyType is the SQL type of the key: a placeholder
// in VALUES has no column to take its type from. keys must be distinct,
// since a repeated one repeats its rows; nil matches nothing.
func PerKeyLateral(keys []any, keyType string, inner drops.Expression) drops.Expression {
	rows := make([]drops.Expression, len(keys))
	for i, k := range keys {
		if i == 0 {
			rows[i] = &Node{Parts: []string{"(CAST(", " AS " + keyType + "))"}, Operands: []drops.Expression{Operand(k)}}
			continue
		}
		rows[i] = &Node{Parts: []string{"(", ")"}, Operands: []drops.Expression{Operand(k)}}
	}
	return &Node{
		Parts: []string{
			"SELECT _ranked.* FROM ",
			" AS _keys (_key) CROSS JOIN LATERAL (",
			") AS _ranked",
		},
		Operands: []drops.Expression{List("(VALUES ", ", ", ")", rows), inner},
	}
}

// CurrentKey is the key a branch of [PerKeyUnion] is being rendered for.
// It binds a different argument in each, so an expression holding one
// belongs to one statement and is rendered by one goroutine.
type CurrentKey struct{ value any }

// WriteSQL implements [drops.Expression].
func (k *CurrentKey) WriteSQL(b *drops.Builder) { b.AddArg(k.value) }

// MaxUnionKeys is the most keys [PerKeyUnion] should be given. SQLite
// refuses a compound of more than 500 by default, and everywhere the
// statement grows with the keys.
const MaxUnionKeys = 500

// PerKeyUnion renders inner once for each key:
//
//	SELECT * FROM (<inner>) AS _ranked UNION ALL SELECT * FROM (<inner>) AS _ranked
//
// inner restricts its key column to current and carries its own ORDER BY
// and LIMIT. keys must satisfy [DistinctKeys]: a repeated one repeats its
// rows.
func PerKeyUnion(keys []any, current *CurrentKey, inner drops.Expression) drops.Expression {
	return drops.ExprFunc(func(b *drops.Builder) {
		for i, k := range keys {
			if i > 0 {
				b.WriteString(" UNION ALL ")
			}
			current.value = k
			b.WriteString("SELECT * FROM (")
			b.Append(inner)
			b.WriteString(") AS _ranked")
		}
	})
}

// DistinctKeys reports whether keys that differ in Go surely differ to
// the server too. Two strings can be one value under its collation, and
// two pointers can hold one number.
func DistinctKeys(keys []any) bool {
	folded := map[string]bool{}
	for _, k := range keys {
		v := reflect.ValueOf(k)
		switch {
		case v.CanInt(), v.CanUint():
		case v.Kind() == reflect.String:
			s := v.String()
			for i := 0; i < len(s); i++ {
				if s[i] >= 0x80 {
					return false
				}
			}
			s = strings.ToLower(strings.TrimRight(s, " "))
			if folded[s] {
				return false
			}
			folded[s] = true
		default:
			return false
		}
	}
	return true
}

// RowNumber renders the ranking column [PerKeyWindow] filters on, to be
// selected by its inner query.
func RowNumber(partition drops.Expression, orderBy []drops.Expression) drops.Expression {
	return &Node{
		Parts:    []string{"ROW_NUMBER() OVER (PARTITION BY ", " ORDER BY ", ") AS _rn"},
		Operands: []drops.Expression{partition, List("", ", ", "", orderBy)},
	}
}

// PerKeyWindow keeps the rows of inner ranked in (offset, offset+limit]:
//
//	SELECT * FROM (<inner>) AS _ranked WHERE _rn > ? AND _rn <= ? ORDER BY _rn
//
// The rows of each key come back in rank order; those of different keys
// are interleaved. Without the ORDER BY a server may return the rows it
// kept in any order. inner selects [RowNumber] among its columns.
func PerKeyWindow(inner drops.Expression, offset, limit int) drops.Expression {
	return &Node{
		Parts: []string{"SELECT * FROM (", ") AS _ranked WHERE _rn > ", " AND _rn <= ", " ORDER BY _rn"},
		Operands: []drops.Expression{
			inner, drops.Param{Value: offset}, drops.Param{Value: offset + limit},
		},
	}
}

// maxPaddedKeys bounds [PadKeys]: past this, lengths repeat too rarely
// for a cached plan to be found again, and the padding is only weight.
const maxPaddedKeys = 4096

// PadKeys extends keys to the next power of two by appending pad.
//
// A list of n bound keys is a different statement for every n, and the
// n of a relation load is however many parents a page happened to have.
// Each new text is parsed, described and planned from scratch and takes
// a slot in the driver's statement cache from one that would have been
// reused. Padded, twelve statements cover every length up to 4096.
//
// pad must not change the answer: repeat a key for IN, use nil where
// keys are joined. Do not use it where bound parameters are scarce.
func PadKeys(keys []any, pad any) []any {
	n := len(keys)
	if n < 2 || n > maxPaddedKeys {
		return keys
	}
	size := 1 << bits.Len(uint(n-1))
	if size == n {
		return keys
	}
	out := make([]any, n, size)
	copy(out, keys)
	for len(out) < size {
		out = append(out, pad)
	}
	return out
}
