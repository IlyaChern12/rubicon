package fenceschema

import (
	"errors"
	"fmt"
	"strings"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Limits of a key expression. They are far above anything a lock key needs
// and keep the parser and the generated trigger small.
const (
	maxKeyExprLen   = 1024
	maxKeyExprDepth = 16
)

// ErrKeyExpr is wrapped by every key expression validation error.
var ErrKeyExpr = errors.New("invalid key expression")

// The key expression runs inside a SECURITY DEFINER trigger on every
// protected write, so only side-effect free functions are allowed.
var keyExprFuncs = map[string]bool{
	"btrim": true, "coalesce": true, "concat": true, "concat_ws": true, "left": true,
	"lower": true, "lpad": true, "ltrim": true, "md5": true, "nullif": true,
	"replace": true, "right": true, "rpad": true, "rtrim": true, "substr": true, "upper": true,
}

var keyExprTypes = map[string]bool{
	"bigint": true, "int": true, "integer": true, "numeric": true, "smallint": true,
	"text": true, "uuid": true, "varchar": true,
}

// KeyExpr is a validated TableMapping.KeyExpr: string and integer literals,
// columns of {row}, ||, casts to a few scalar types and calls of an allowed
// list of functions. Anything else is rejected, so the expression cannot
// read other tables or call functions with side effects.
type KeyExpr struct {
	root    exprNode
	columns []string
}

// ParseKeyExpr validates a key expression.
func ParseKeyExpr(src string) (*KeyExpr, error) {
	if len(src) > maxKeyExprLen {
		return nil, fmt.Errorf("%w: longer than %d bytes", ErrKeyExpr, maxKeyExprLen)
	}
	toks, err := lexKeyExpr(src)
	if err != nil {
		return nil, err
	}
	p := &keyExprParser{toks: toks}
	root, err := p.parseExpr(0)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.toks) {
		return nil, fmt.Errorf("%w: unexpected %s", ErrKeyExpr, p.toks[p.pos])
	}
	if len(p.columns) == 0 {
		return nil, fmt.Errorf("%w: no column of %s is referenced", ErrKeyExpr, contracts.RowPlaceholder)
	}
	return &KeyExpr{root: root, columns: p.columns}, nil
}

// Columns lists the referenced columns in order of appearance.
func (k *KeyExpr) Columns() []string {
	return append([]string(nil), k.columns...)
}

// Render returns the expression as SQL with {row} replaced by row, which is
// NEW or OLD.
func (k *KeyExpr) Render(row string) string {
	var b strings.Builder
	k.root.render(&b, row)
	return b.String()
}

type exprNode interface {
	render(b *strings.Builder, row string)
}

type (
	stringLit  string
	numberLit  string
	columnRef  string
	concatExpr []exprNode
	castExpr   struct {
		inner exprNode
		typ   string
	}
	callExpr struct {
		name string
		args []exprNode
	}
	parenExpr struct{ inner exprNode }
)

func (s stringLit) render(b *strings.Builder, _ string) {
	b.WriteString(quoteLiteral(string(s)))
}

func (n numberLit) render(b *strings.Builder, _ string) {
	b.WriteString(string(n))
}

func (c columnRef) render(b *strings.Builder, row string) {
	b.WriteString(row)
	b.WriteByte('.')
	b.WriteString(quoteIdent(string(c)))
}

func (c concatExpr) render(b *strings.Builder, row string) {
	for i, n := range c {
		if i > 0 {
			b.WriteString(" || ")
		}
		n.render(b, row)
	}
}

func (c castExpr) render(b *strings.Builder, row string) {
	c.inner.render(b, row)
	b.WriteString("::")
	b.WriteString(c.typ)
}

func (c callExpr) render(b *strings.Builder, row string) {
	b.WriteString(c.name)
	b.WriteByte('(')
	for i, a := range c.args {
		if i > 0 {
			b.WriteString(", ")
		}
		a.render(b, row)
	}
	b.WriteByte(')')
}

func (p parenExpr) render(b *strings.Builder, row string) {
	b.WriteByte('(')
	p.inner.render(b, row)
	b.WriteByte(')')
}

type tokKind int

const (
	tokString tokKind = iota + 1
	tokNumber
	tokColumn
	tokIdent
	tokConcat
	tokCast
	tokLParen
	tokRParen
	tokComma
)

type token struct {
	kind tokKind
	text string
	pos  int
}

func (t token) String() string {
	return fmt.Sprintf("%q at offset %d", t.text, t.pos)
}

func lexKeyExpr(src string) ([]token, error) {
	var toks []token
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'':
			s, n, err := lexQuoted(src[i:], '\'')
			if err != nil {
				return nil, fmt.Errorf("%w: string literal at offset %d: %w", ErrKeyExpr, i, err)
			}
			toks = append(toks, token{tokString, s, i})
			i += n
		case isDigit(c):
			j := i
			for j < len(src) && isDigit(src[j]) {
				j++
			}
			toks = append(toks, token{tokNumber, src[i:j], i})
			i = j
		case strings.HasPrefix(src[i:], contracts.RowPlaceholder):
			col, n, err := lexColumn(src[i+len(contracts.RowPlaceholder):])
			if err != nil {
				return nil, fmt.Errorf("%w: column at offset %d: %w", ErrKeyExpr, i, err)
			}
			toks = append(toks, token{tokColumn, col, i})
			i += len(contracts.RowPlaceholder) + n
		case strings.HasPrefix(src[i:], "||"):
			toks = append(toks, token{tokConcat, "||", i})
			i += 2
		case strings.HasPrefix(src[i:], "::"):
			j := i + 2
			for j < len(src) && src[j] == ' ' {
				j++
			}
			name, n := lexIdent(src[j:])
			if n == 0 {
				return nil, fmt.Errorf("%w: cast without type at offset %d", ErrKeyExpr, i)
			}
			toks = append(toks, token{tokCast, strings.ToLower(name), i})
			i = j + n
		case c == '(':
			toks = append(toks, token{tokLParen, "(", i})
			i++
		case c == ')':
			toks = append(toks, token{tokRParen, ")", i})
			i++
		case c == ',':
			toks = append(toks, token{tokComma, ",", i})
			i++
		case isIdentStart(c):
			name, n := lexIdent(src[i:])
			toks = append(toks, token{tokIdent, strings.ToLower(name), i})
			i += n
		default:
			return nil, fmt.Errorf("%w: unexpected character %q at offset %d", ErrKeyExpr, c, i)
		}
	}
	if len(toks) == 0 {
		return nil, fmt.Errorf("%w: empty", ErrKeyExpr)
	}
	return toks, nil
}

// lexQuoted reads a quoted token starting at s[0] == q, where a doubled q
// stands for itself. It returns the unquoted text and the bytes consumed.
// '$' is refused because the generated function body is dollar-quoted.
func lexQuoted(s string, q byte) (string, int, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == q && i+1 < len(s) && s[i+1] == q:
			b.WriteByte(q)
			i++
		case s[i] == q:
			return b.String(), i + 1, nil
		case s[i] == '$':
			return "", 0, errors.New("'$' is not allowed")
		case s[i] == '\\':
			// Its meaning depends on standard_conforming_strings.
			return "", 0, errors.New("backslash is not allowed")
		case s[i] == 0:
			return "", 0, errors.New("NUL byte")
		default:
			b.WriteByte(s[i])
		}
	}
	return "", 0, errors.New("not terminated")
}

func lexColumn(s string) (string, int, error) {
	if s == "" || s[0] != '.' {
		return "", 0, fmt.Errorf("%s must be followed by .column", contracts.RowPlaceholder)
	}
	if len(s) > 1 && s[1] == '"' {
		name, n, err := lexQuoted(s[1:], '"')
		if err != nil {
			return "", 0, err
		}
		if name == "" || len(name) > 63 {
			return "", 0, errors.New("quoted column name must be 1 to 63 bytes")
		}
		return name, 1 + n, nil
	}
	name, n := lexIdent(s[1:])
	if n == 0 {
		return "", 0, fmt.Errorf("%s must be followed by .column", contracts.RowPlaceholder)
	}
	if len(name) > 63 {
		return "", 0, errors.New("column name longer than 63 bytes")
	}
	// Unquoted identifiers fold to lower case in PostgreSQL.
	return strings.ToLower(name), 1 + n, nil
}

func lexIdent(s string) (string, int) {
	if s == "" || !isIdentStart(s[0]) {
		return "", 0
	}
	i := 1
	for i < len(s) && (isIdentStart(s[i]) || isDigit(s[i])) {
		i++
	}
	return s[:i], i
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

type keyExprParser struct {
	toks    []token
	pos     int
	columns []string
}

func (p *keyExprParser) peek() (token, bool) {
	if p.pos >= len(p.toks) {
		return token{}, false
	}
	return p.toks[p.pos], true
}

func (p *keyExprParser) errEOF() error {
	return fmt.Errorf("%w: unexpected end", ErrKeyExpr)
}

// expr := term ('||' term)*
func (p *keyExprParser) parseExpr(depth int) (exprNode, error) {
	if depth > maxKeyExprDepth {
		return nil, fmt.Errorf("%w: nested deeper than %d", ErrKeyExpr, maxKeyExprDepth)
	}
	first, err := p.parseTerm(depth)
	if err != nil {
		return nil, err
	}
	parts := concatExpr{first}
	for {
		t, ok := p.peek()
		if !ok || t.kind != tokConcat {
			break
		}
		p.pos++
		next, err := p.parseTerm(depth)
		if err != nil {
			return nil, err
		}
		parts = append(parts, next)
	}
	if len(parts) == 1 {
		return first, nil
	}
	return parts, nil
}

// term := primary ('::' type)*
func (p *keyExprParser) parseTerm(depth int) (exprNode, error) {
	n, err := p.parsePrimary(depth)
	if err != nil {
		return nil, err
	}
	for {
		t, ok := p.peek()
		if !ok || t.kind != tokCast {
			return n, nil
		}
		if !keyExprTypes[t.text] {
			return nil, fmt.Errorf("%w: cast to %s is not allowed", ErrKeyExpr, t.text)
		}
		p.pos++
		n = castExpr{inner: n, typ: t.text}
	}
}

// primary := string | number | column | ident '(' [expr (',' expr)*] ')' | '(' expr ')'
func (p *keyExprParser) parsePrimary(depth int) (exprNode, error) {
	t, ok := p.peek()
	if !ok {
		return nil, p.errEOF()
	}
	p.pos++
	switch t.kind {
	case tokString:
		return stringLit(t.text), nil
	case tokNumber:
		return numberLit(t.text), nil
	case tokColumn:
		p.columns = append(p.columns, t.text)
		return columnRef(t.text), nil
	case tokLParen:
		inner, err := p.parseExpr(depth + 1)
		if err != nil {
			return nil, err
		}
		if err := p.expect(tokRParen); err != nil {
			return nil, err
		}
		return parenExpr{inner: inner}, nil
	case tokIdent:
		if !keyExprFuncs[t.text] {
			return nil, fmt.Errorf("%w: function %s is not allowed", ErrKeyExpr, t.text)
		}
		return p.parseCall(t.text, depth)
	default:
		return nil, fmt.Errorf("%w: unexpected %s", ErrKeyExpr, t)
	}
}

func (p *keyExprParser) parseCall(name string, depth int) (exprNode, error) {
	if err := p.expect(tokLParen); err != nil {
		return nil, err
	}
	call := callExpr{name: name}
	if t, ok := p.peek(); ok && t.kind == tokRParen {
		p.pos++
		return call, nil
	}
	for {
		arg, err := p.parseExpr(depth + 1)
		if err != nil {
			return nil, err
		}
		call.args = append(call.args, arg)
		t, ok := p.peek()
		if !ok {
			return nil, p.errEOF()
		}
		p.pos++
		switch t.kind {
		case tokComma:
		case tokRParen:
			return call, nil
		default:
			return nil, fmt.Errorf("%w: unexpected %s in arguments of %s", ErrKeyExpr, t, name)
		}
	}
}

func (p *keyExprParser) expect(kind tokKind) error {
	t, ok := p.peek()
	if !ok {
		return p.errEOF()
	}
	if t.kind != kind {
		return fmt.Errorf("%w: unexpected %s", ErrKeyExpr, t)
	}
	p.pos++
	return nil
}

func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
