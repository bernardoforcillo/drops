package engine

import "strings"

// TablesIn returns the tables a query reads, taken from its text, without
// their schema. ok is false when something it reads from has no name to
// take: a table function, a file, or text this reader does not follow.
//
// It may return a name that is not a table, such as that of a CTE. For
// what it is used for, which is depending on them, one too many is
// harmless and one too few is not. A view is returned as itself: what it
// reads from is not in the query.
func TablesIn(sql string) (tables []string, ok bool) {
	type frame struct {
		query bool // SELECT was seen, so FROM names a source
		first bool // nothing was seen yet
		from  bool // in a FROM clause, where a comma starts a source
		want  bool // the next token is a source
	}
	stack := []frame{{first: true, query: true}}
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			tables = append(tables, name)
		}
	}
	prev := ""
	lex := lexer{sql: sql}
	for {
		tok := lex.next()
		if tok.kind == tokBad {
			return nil, false
		}
		top := &stack[len(stack)-1]
		if tok.kind == tokEnd {
			return tables, len(stack) == 1 && !top.want
		}
		word := ""
		if tok.kind == tokWord {
			word = strings.ToUpper(tok.text)
		}
		first := top.first
		top.first = false

		if top.want {
			switch {
			case word == "LATERAL" || word == "ONLY":
				continue
			case word == "SELECT" || word == "WITH" || word == "VALUES":
				top.want, top.from = false, false
			case tok.text == "(" && tok.kind == tokOther:
				top.want = false
				stack = append(stack, frame{first: true, from: true, want: true})
				prev = ""
				continue
			case tok.kind == tokWord || tok.kind == tokQuoted:
				name := tok
				for lex.skip('.') {
					if name = lex.next(); name.kind != tokWord && name.kind != tokQuoted {
						return nil, false
					}
				}
				top.want = false
				if lex.peek() == '(' && name.kind == tokWord {
					switch strings.ToUpper(name.text) {
					case "UNNEST", "GENERATE_SERIES", "JSON_EACH", "JSON_TREE", "JSON_TABLE", "NUMBERS":
						prev = ""
						continue
					}
					return nil, false
				}
				add(name.text)
				if name.kind == tokWord {
					// PostgreSQL folds a bare name.
					add(strings.ToLower(name.text))
				}
				prev = ""
				continue
			case first && tok.text == ")":
			default:
				return nil, false
			}
		}

		switch {
		case tok.kind == tokOther && tok.text == "(":
			stack = append(stack, frame{first: true})
		case tok.kind == tokOther && tok.text == ")":
			if len(stack) == 1 {
				return nil, false
			}
			stack = stack[:len(stack)-1]
		case tok.kind == tokOther && tok.text == ",":
			top.want = top.from
		case word == "SELECT":
			top.query, top.from = true, false
		case word == "FROM":
			if (top.query || first) && prev != "DISTINCT" {
				top.query, top.from, top.want = true, true, true
			}
		case word == "JOIN" || word == "STRAIGHT_JOIN":
			// ClickHouse: ARRAY JOIN names a column.
			top.want = prev != "ARRAY"
		case word == "TABLE" || word == "EXECUTE" || word == "CALL":
			return nil, false
		case word == "WHERE", word == "PREWHERE", word == "GROUP", word == "HAVING", word == "ORDER",
			word == "LIMIT", word == "OFFSET", word == "FETCH", word == "WINDOW", word == "QUALIFY",
			word == "UNION", word == "INTERSECT", word == "EXCEPT", word == "SETTINGS":
			top.from = false
		}
		prev = word
	}
}

const (
	tokEnd = iota
	tokBad
	tokWord   // a bare identifier or keyword
	tokQuoted // a quoted identifier
	tokOther
)

type sqlToken struct {
	kind int
	text string
}

type lexer struct {
	sql string
	pos int
}

func (l *lexer) peek() byte {
	for l.pos < len(l.sql) && strings.IndexByte(" \t\r\n", l.sql[l.pos]) >= 0 {
		l.pos++
	}
	if l.pos == len(l.sql) {
		return 0
	}
	return l.sql[l.pos]
}

func (l *lexer) skip(c byte) bool {
	if l.peek() != c {
		return false
	}
	l.pos++
	return true
}

func isWordByte(c byte) bool {
	return c == '_' || c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func (l *lexer) next() sqlToken {
	c := l.peek()
	if c == 0 {
		if l.pos < len(l.sql) {
			return sqlToken{kind: tokBad}
		}
		return sqlToken{kind: tokEnd}
	}
	start := l.pos
	l.pos++
	rest := l.sql[start:]
	switch {
	case c == '\'' || c == '"' || c == '`':
		var text strings.Builder
		for ; l.pos < len(l.sql); l.pos++ {
			switch ch := l.sql[l.pos]; {
			case ch == '\\':
				// An escape in some dialects and a character in others.
				return sqlToken{kind: tokBad}
			case ch != c:
				text.WriteByte(ch)
			case l.pos+1 < len(l.sql) && l.sql[l.pos+1] == c:
				text.WriteByte(ch)
				l.pos++
			default:
				l.pos++
				if c == '\'' {
					return sqlToken{kind: tokOther, text: "'"}
				}
				return sqlToken{kind: tokQuoted, text: text.String()}
			}
		}
		return sqlToken{kind: tokBad}
	case strings.HasPrefix(rest, "--"), strings.HasPrefix(rest, "/*"), c == '#', c == ';':
		// A comment in some dialects at least.
		return sqlToken{kind: tokBad}
	case c == '$' && (len(rest) < 2 || rest[1] < '0' || rest[1] > '9'):
		// A dollar-quoted string.
		return sqlToken{kind: tokBad}
	case isWordByte(c):
		for l.pos < len(l.sql) && (isWordByte(l.sql[l.pos]) || l.sql[l.pos] == '$') {
			l.pos++
		}
		return sqlToken{kind: tokWord, text: l.sql[start:l.pos]}
	}
	return sqlToken{kind: tokOther, text: string(c)}
}
