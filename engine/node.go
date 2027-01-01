package engine

import (
	"strings"

	"github.com/bernardoforcillo/drops"
)

// Node is literal SQL interleaved with operands: Parts[0], Operands[0],
// Parts[1], and so on. Parts is one longer than Operands.
//
// It is a value rather than a closure so that what it is made of can be
// read without rendering it, which is what [Escapes] does.
type Node struct {
	Parts    []string
	Operands []drops.Expression
}

// WriteSQL implements [drops.Expression].
func (n *Node) WriteSQL(b *drops.Builder) {
	for i, p := range n.Parts {
		b.WriteString(p)
		if i < len(n.Operands) {
			b.Append(n.Operands[i])
		}
	}
}

// Template implements [Template].
func (n *Node) Template() (parts []string, operands []drops.Expression) {
	return n.Parts, n.Operands
}

// Template is an expression made of literal text and operands that can
// say so. What it returns must be exactly what its WriteSQL writes; one
// that cannot promise that for its current value returns nil parts.
//
// A dialect with a node type of its own implements it to be recognised
// here on the same terms as [Node].
type Template interface {
	drops.Expression
	Template() (parts []string, operands []drops.Expression)
}

// Atom is an expression that always renders as one indivisible term: a
// column reference. SQLAtom returns the receiver.
//
// Returning it is the check. A type embedding a column inherits the
// method along with the column, and may render as something else
// entirely; what it inherits still returns the column, so the two
// differ and the promise is not taken.
type Atom interface {
	drops.Expression
	SQLAtom() drops.Expression
}

// Operand returns v when it is an expression and binds it otherwise.
func Operand(v any) drops.Expression {
	if e, ok := v.(drops.Expression); ok {
		return e
	}
	return drops.Param{Value: v}
}

// Operands is [Operand] over a list.
func Operands(values []any) []drops.Expression {
	out := make([]drops.Expression, len(values))
	for i, v := range values {
		out[i] = Operand(v)
	}
	return out
}

// Infix renders (left op right).
func Infix(left any, op string, right any) drops.Expression {
	return &Node{
		Parts:    []string{"(", " " + op + " ", ")"},
		Operands: []drops.Expression{Operand(left), Operand(right)},
	}
}

// Postfix renders (e op), as in (x IS NULL).
func Postfix(e any, op string) drops.Expression {
	return &Node{Parts: []string{"(", " " + op + ")"}, Operands: []drops.Expression{Operand(e)}}
}

// List renders items between open and closing, separated by sep.
func List(open, sep, closing string, items []drops.Expression) drops.Expression {
	if len(items) == 0 {
		return drops.Raw(open + closing)
	}
	parts := make([]string, len(items)+1)
	parts[0] = open
	for i := 1; i < len(items); i++ {
		parts[i] = sep
	}
	parts[len(items)] = closing
	return &Node{Parts: parts, Operands: items}
}

// And joins the non-nil predicates with AND. None renders TRUE, and one
// renders as itself.
func And(preds ...drops.Expression) drops.Expression { return join(" AND ", "TRUE", preds) }

// Or joins the non-nil predicates with OR. None renders FALSE, and one
// renders as itself.
func Or(preds ...drops.Expression) drops.Expression { return join(" OR ", "FALSE", preds) }

func join(sep, empty string, preds []drops.Expression) drops.Expression {
	kept := make([]drops.Expression, 0, len(preds))
	for _, p := range preds {
		if p != nil {
			kept = append(kept, p)
		}
	}
	switch len(kept) {
	case 0:
		return drops.Raw(empty)
	case 1:
		return kept[0]
	}
	for i, p := range kept {
		kept[i] = Bracket(p)
	}
	return List("(", sep, ")", kept)
}

// Not renders (NOT p). A nil p is the empty conjunction.
func Not(p drops.Expression) drops.Expression {
	if p == nil {
		p = And()
	}
	return &Node{Parts: []string{"(NOT ", ")"}, Operands: []drops.Expression{Bracket(p)}}
}

// Bracket wraps e in parentheses when [Escapes] says it needs them, and
// returns it unchanged when not.
func Bracket(e drops.Expression) drops.Expression {
	if e == nil || !Escapes(e) {
		return e
	}
	return &Node{Parts: []string{"(", ")"}, Operands: []drops.Expression{e}}
}

// Escapes reports whether e's rendering can reach past itself when
// another predicate is written beside it: a boolean operator outside
// any bracket, which re-associates, or a comment or statement break,
// which swallows what follows.
//
// AND binds tighter than OR, so a caller's "a OR b" joined bare to a
// tenant guard means "a OR (b AND guard)", and every tenant's rows
// matching a come back.
//
// An expression this package can read is decided by reading it. Any
// other is rendered and its text inspected, which costs a render; a
// nested filter used to pay that once per level of nesting.
func Escapes(e drops.Expression) bool {
	if closed(e) {
		return false
	}
	sql, _ := drops.String(e)
	return escapes(sql)
}

func escapes(sql string) bool {
	depth, quote := 0, byte(0)
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
		case ';':
			return true
		case '-':
			if depth == 0 && i+1 < len(sql) && sql[i+1] == '-' {
				return true
			}
		case '/':
			if depth == 0 && i+1 < len(sql) && sql[i+1] == '*' {
				return true
			}
		case ' ':
			if depth != 0 {
				continue
			}
			rest := sql[i:]
			for _, op := range []string{" or ", " and "} {
				if len(rest) >= len(op) && strings.EqualFold(rest[:len(op)], op) {
					return true
				}
			}
		}
	}
	// Quoting or bracketing this could not follow to the end: where the
	// term stops is then a question about escape conventions the server
	// settles and this does not. Being wrong in this direction costs a
	// pair of parentheses; in the other, the predicate beside it.
	return depth != 0 || quote != 0
}

// closed reports whether e is a bracketed term by construction.
//
// It is true only when nothing opaque is involved: the text opens a
// bracket that closes on its last byte, holds no quote, comment or
// statement break, and every operand is a bound value, an [Atom] or
// itself closed. False means "render it and look", never "it escapes".
func closed(e drops.Expression) bool {
	t, ok := e.(Template)
	if !ok {
		return false
	}
	parts, operands := t.Template()
	if len(parts) == 0 || len(parts) != len(operands)+1 {
		return false
	}
	depth := 0
	for i, part := range parts {
		for j := 0; j < len(part); j++ {
			switch part[j] {
			case '(':
				depth++
			case ')':
				depth--
			case '\'', '"', '`', ';', '-', '/', '#', '\\':
				return false
			}
			last := i == len(parts)-1 && j == len(part)-1
			if depth < 1 && !last {
				return false
			}
		}
		if i == len(operands) {
			break
		}
		if depth < 1 || !inert(operands[i]) {
			return false
		}
	}
	return depth == 0
}

func inert(e drops.Expression) bool {
	switch v := e.(type) {
	case drops.Param:
		return true
	case Atom:
		return v.SQLAtom() == e
	}
	return closed(e)
}
