package engine

import (
	"math/bits"

	"github.com/bernardoforcillo/drops"
)

// Rows-per-parent: "the latest three posts of each of these authors".
//
// There are two ways to write it and neither is always right, so the
// choice is the caller's.
//
// [PerKeyLateral] runs the child query once per key. With an index
// whose first column is the key, each run is a short index read and the
// cost follows the rows returned. Without one, each run is a scan of the
// whole child table, once per parent.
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
//	SELECT * FROM (<inner>) AS _ranked WHERE _rn > ? AND _rn <= ?
//
// inner selects [RowNumber] among its columns.
func PerKeyWindow(inner drops.Expression, offset, limit int) drops.Expression {
	return &Node{
		Parts: []string{"SELECT * FROM (", ") AS _ranked WHERE _rn > ", " AND _rn <= ", ""},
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
