package engine

import "github.com/bernardoforcillo/drops"

// SeekKey is one column of an ordering and the value the walk is
// standing on, described in the direction of the walk: a dialect paging
// backward flips Desc and the NULL placement before it gets here.
type SeekKey struct {
	// Col is the ordering column.
	Col drops.Expression
	// Value is the cursor's value for it; nil is SQL NULL.
	Value any
	// Desc says the walk moves towards smaller values.
	Desc bool
	// Nullable says the column can hold NULL. False for a NOT NULL
	// column, and it matters: an ordering whose NULLs are still ahead
	// cannot be reduced to a single range.
	Nullable bool
	// NullsFirst says NULLs precede the values in the direction of the
	// walk. Databases disagree on the default, so the dialect resolves
	// it.
	NullsFirst bool
}

// nullsAhead reports whether NULL rows still lie past a non-NULL value.
func (k SeekKey) nullsAhead() bool { return k.Nullable && !k.NullsFirst }

func (k SeekKey) op() string {
	if k.Desc {
		return "<"
	}
	return ">"
}

// Seek builds the predicate "strictly past this position" for a
// lexicographic ordering over keys. It returns nil when nothing can be
// past it, which the caller renders as its dialect's FALSE.
//
// How it is spelled decides whether a page costs the same at any depth.
// The literal expansion
//
//	   (k1 > v1)
//	OR (k1 = v1 AND k2 > v2)
//	OR (k1 = v1 AND k2 = v2 AND k3 > v3)
//
// is a disjunction, and most planners cannot turn one into a position in
// the ordering's index: the scan starts at the first row and discards
// every row of every earlier page. So the first of these that holds is
// used:
//
//   - (k1, k2) > (v1, v2), given [Capabilities.RowSeek], when every key
//     moves the same way and no NULL is involved. The index seeks to the
//     exact boundary.
//   - the expansion alone, given [Capabilities.DisjunctionSeek].
//   - (k1 >= v1) AND (expansion) otherwise. The first key bounds the
//     scan and only its ties are filtered. This is also what mixed
//     directions get.
//   - the expansion alone, when the first key's NULLs are still ahead or
//     the cursor stands on one. No single range covers that and the scan
//     is not bounded; declare the first key NOT NULL to avoid it.
//
// All of them are NULL-aware. NULL compared with = or > is NULL, so a
// plain comparison would drop the row the walk stands on and everything
// after it: an empty page that reads exactly like the end of the data.
func Seek(keys []SeekKey, caps Capabilities) drops.Expression {
	if caps.RowSeek {
		if row := seekRow(keys); row != nil {
			return row
		}
	}
	ors := make([]drops.Expression, 0, len(keys))
	for i, k := range keys {
		past := k.past()
		if past == nil {
			// Nothing sorts past this key's value. The disjunct is
			// absent rather than false; later keys still contribute.
			continue
		}
		ands := make([]drops.Expression, 0, i+1)
		for _, lead := range keys[:i] {
			ands = append(ands, lead.at())
		}
		ors = append(ors, And(append(ands, past)...))
	}
	switch len(ors) {
	case 0:
		return nil
	case 1:
		return ors[0]
	}
	if !caps.DisjunctionSeek && keys[0].Value != nil && !keys[0].nullsAhead() {
		return And(Infix(keys[0].Col, keys[0].op()+"=", keys[0].Value), Or(ors...))
	}
	return Or(ors...)
}

// seekRow is the row comparison, or nil when it would not select what
// the expansion selects. NULLs already behind the walk are fine:
// comparing one yields NULL, which excludes the row, and behind is
// where it belongs.
func seekRow(keys []SeekKey) drops.Expression {
	if len(keys) < 2 {
		return nil
	}
	cols := make([]drops.Expression, len(keys))
	vals := make([]drops.Expression, len(keys))
	for i, k := range keys {
		if k.Value == nil || k.Desc != keys[0].Desc || k.nullsAhead() {
			return nil
		}
		cols[i], vals[i] = k.Col, Operand(k.Value)
	}
	return Infix(List("(", ", ", ")", cols), keys[0].op(), List("(", ", ", ")", vals))
}

// at is the equality term for a leading key.
func (k SeekKey) at() drops.Expression {
	if k.Value == nil {
		return Postfix(k.Col, "IS NULL")
	}
	return Infix(k.Col, "=", k.Value)
}

// past is the "strictly past this value" term for one key, or nil when
// nothing can be.
func (k SeekKey) past() drops.Expression {
	if k.Value == nil {
		if k.NullsFirst {
			return Postfix(k.Col, "IS NOT NULL")
		}
		return nil
	}
	strict := Infix(k.Col, k.op(), k.Value)
	if k.nullsAhead() {
		return Or(strict, Postfix(k.Col, "IS NULL"))
	}
	return strict
}
