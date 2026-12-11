// Package query parses the search language and turns it into SQL.
//
// The language follows Papertrail's:
//
//	access denied          both words, anywhere in the message or program name
//	"access denied"        the phrase ('single quotes' work too)
//	-sshd                  without the word (NOT sshd works too)
//	sshd OR cron           either; AND binds tighter than OR
//	(sshd OR cron) -root   parentheses group
//	host:web-01            the system named web-01; * is a wildcard: host:web-*
//	program:sshd           the program (app name), exactly; * is a wildcard
//	message:"login invalid" only in the message, not the program name
//	severity:err           err or anything more severe
//	facility:auth          that facility
//
// Text matching is case-insensitive. Words match anywhere, including inside
// longer words. Only known field names are fields: "error: disk" is the two
// words "error:" and "disk", as log messages are full of colons.
package query

import (
	"fmt"
	"strings"
)

// Node is a parsed query: Term, Not, And or Or.
type Node interface{ node() }

// Term matches text, in a field or (Field "") in the message or program.
type Term struct {
	Field string // canonical field name, or "" for the default
	Value string
}

type Not struct{ X Node }
type And struct{ Xs []Node }
type Or struct{ Xs []Node }

func (Term) node() {}
func (Not) node()  {}
func (And) node()  {}
func (Or) node()   {}

// Error is a problem with the query, at a byte offset into it.
type Error struct {
	Pos int
	Msg string
}

func (e *Error) Error() string { return e.Msg }

// fields maps each accepted field name to its canonical name.
var fields = map[string]string{
	"host": "host", "hostname": "host", "system": "host",
	"program": "program", "app": "program",
	"message": "message", "msg": "message",
	"severity": "severity", "sev": "severity",
	"facility": "facility",
}

// Parse parses a query. An empty or all-blank query gives a nil Node.
func Parse(s string) (Node, error) {
	toks, err := lex(s)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, src: s}
	if len(toks) == 0 {
		return nil, nil
	}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tEOF {
		if t.kind == tRParen {
			return nil, &Error{t.pos, "There's a ) without a matching (."}
		}
		return nil, &Error{t.pos, fmt.Sprintf("Unexpected %q.", t.text)}
	}
	return n, nil
}

// ---- lexer ----

type tokKind int

const (
	tEOF tokKind = iota
	tTerm
	tLParen
	tRParen
	tNot // "-" prefix or NOT
	tOr
	tAnd
)

type token struct {
	kind  tokKind
	pos   int
	text  string // as written, for messages
	field string // tTerm: canonical field or ""
	value string // tTerm: the text to match
}

func lex(s string) ([]token, error) {
	var toks []token
	depth := 0 // open groups, so a word's trailing ")" can close one
	i := 0
	for {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		switch c := s[i]; {
		case c == '(':
			toks = append(toks, token{kind: tLParen, pos: i, text: "("})
			depth++
			i++
			continue
		case c == ')':
			toks = append(toks, token{kind: tRParen, pos: i, text: ")"})
			depth--
			i++
			continue
		case c == '-' && i+1 < len(s) && !isSpace(s[i+1]) && s[i+1] != ')':
			toks = append(toks, token{kind: tNot, pos: i, text: "-"})
			i++
			continue
		case c == '"' || c == '\'':
			v, n, err := phrase(s, i)
			if err != nil {
				return nil, err
			}
			toks = append(toks, token{kind: tTerm, pos: start, text: s[start:n], value: v})
			i = n
			continue
		}

		// A word: up to a space, or a ")" that closes a group. Parentheses
		// inside the word are kept if they balance, as in pam_unix(cron:session).
		local := 0
		for i < len(s) && !isSpace(s[i]) {
			if s[i] == '(' {
				local++
			} else if s[i] == ')' {
				if local > 0 {
					local--
				} else if depth > 0 {
					break
				}
			}
			i++
		}
		word := s[start:i]
		switch word {
		case "OR":
			toks = append(toks, token{kind: tOr, pos: start, text: word})
			continue
		case "AND":
			toks = append(toks, token{kind: tAnd, pos: start, text: word})
			continue
		case "NOT":
			toks = append(toks, token{kind: tNot, pos: start, text: word})
			continue
		}

		t := token{kind: tTerm, pos: start, text: word, value: word}
		if name, rest, ok := strings.Cut(word, ":"); ok {
			if f, known := fields[strings.ToLower(name)]; known {
				t.field = f
				vstart := start + len(name) + 1
				if rest != "" && (rest[0] == '"' || rest[0] == '\'') {
					// field:"a phrase": the word stopped at the first space
					// inside it, so read the phrase from the source.
					v, n, err := phrase(s, vstart)
					if err != nil {
						return nil, err
					}
					t.value, t.text, i = v, s[start:n], n
				} else {
					t.value = rest
				}
				if t.value == "" {
					return nil, &Error{start, fmt.Sprintf("%s: needs something after it, like %s", name, example(f))}
				}
			}
		}
		toks = append(toks, t)
	}
	return toks, nil
}

// phrase reads a quoted string starting at s[i], returning its contents and
// the offset after the closing quote. Backslash escapes the quote or itself.
func phrase(s string, i int) (string, int, error) {
	q := s[i]
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == '\\' && j+1 < len(s) && (s[j+1] == q || s[j+1] == '\\'):
			b.WriteByte(s[j+1])
			j++
		case s[j] == q:
			if b.Len() == 0 {
				return "", 0, &Error{i, "Empty quotes don't match anything; put some text between them."}
			}
			return b.String(), j + 1, nil
		default:
			b.WriteByte(s[j])
		}
	}
	return "", 0, &Error{i, fmt.Sprintf("The quote %c here is never closed.", q)}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func example(field string) string {
	switch field {
	case "host":
		return "host:web-01"
	case "program":
		return "program:sshd"
	case "severity":
		return "severity:err"
	case "facility":
		return "facility:auth"
	}
	return `message:"login failed"`
}

// ---- parser ----

type parser struct {
	toks []token
	i    int
	src  string
}

func (p *parser) peek() token {
	if p.i < len(p.toks) {
		return p.toks[p.i]
	}
	return token{kind: tEOF, pos: len(p.src)}
}

func (p *parser) next() token { t := p.peek(); p.i++; return t }

func (p *parser) or() (Node, error) {
	first, err := p.and()
	if err != nil {
		return nil, err
	}
	xs := []Node{first}
	for p.peek().kind == tOr {
		op := p.next()
		if k := p.peek().kind; k == tEOF || k == tRParen || k == tOr {
			return nil, &Error{op.pos, "OR needs something on both sides."}
		}
		n, err := p.and()
		if err != nil {
			return nil, err
		}
		xs = append(xs, n)
	}
	if len(xs) == 1 {
		return first, nil
	}
	return Or{xs}, nil
}

func (p *parser) and() (Node, error) {
	var xs []Node
	for {
		t := p.peek()
		if t.kind == tEOF || t.kind == tRParen || t.kind == tOr {
			break
		}
		if t.kind == tAnd {
			p.next()
			if len(xs) == 0 {
				return nil, &Error{t.pos, "AND needs something on both sides."}
			}
			if k := p.peek().kind; k == tEOF || k == tRParen || k == tOr || k == tAnd {
				return nil, &Error{t.pos, "AND needs something on both sides."}
			}
			continue
		}
		n, err := p.unary()
		if err != nil {
			return nil, err
		}
		xs = append(xs, n)
	}
	switch len(xs) {
	case 0:
		t := p.peek()
		if t.kind == tOr {
			return nil, &Error{t.pos, "OR needs something on both sides."}
		}
		return nil, &Error{t.pos, "Empty parentheses don't match anything."}
	case 1:
		return xs[0], nil
	}
	return And{xs}, nil
}

func (p *parser) unary() (Node, error) {
	t := p.next()
	switch t.kind {
	case tNot:
		if k := p.peek().kind; k == tEOF || k == tRParen || k == tOr || k == tAnd {
			return nil, &Error{t.pos, fmt.Sprintf("%s needs something after it to leave out.", t.text)}
		}
		n, err := p.unary()
		if err != nil {
			return nil, err
		}
		return Not{n}, nil
	case tLParen:
		n, err := p.or()
		if err != nil {
			return nil, err
		}
		if c := p.next(); c.kind != tRParen {
			return nil, &Error{t.pos, "This ( is never closed."}
		}
		return n, nil
	case tTerm:
		return Term{Field: t.field, Value: t.value}, nil
	}
	return nil, &Error{t.pos, fmt.Sprintf("Unexpected %q.", t.text)}
}

// String shows the parsed structure, for tests and debugging:
// and(word, not(program:"sshd")).
func String(n Node) string {
	switch n := n.(type) {
	case nil:
		return "<empty>"
	case Term:
		if n.Field == "" {
			return fmt.Sprintf("%q", n.Value)
		}
		return fmt.Sprintf("%s:%q", n.Field, n.Value)
	case Not:
		return "not(" + String(n.X) + ")"
	case And:
		return "and(" + list(n.Xs) + ")"
	case Or:
		return "or(" + list(n.Xs) + ")"
	}
	return fmt.Sprintf("%T", n)
}

func list(xs []Node) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = String(x)
	}
	return strings.Join(s, ", ")
}
