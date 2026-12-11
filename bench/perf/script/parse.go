package script

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxSize is the largest script Parse accepts, in bytes.
const MaxSize = 1 << 20

// MaxDepth is the deepest sequence nesting Parse accepts.
const MaxDepth = 64

// headerEnd is the line that ends the property header.
const headerEnd = "---"

// ErrSyntax is the sentinel wrapped by every syntax *Error from Parse.
var ErrSyntax = errors.New("script: syntax error")

var (
	identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	keyRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\-]*$`)
	intRe   = regexp.MustCompile(`^\d+$`)
	floatRe = regexp.MustCompile(`^\d+(\.\d+([eE][+-]?\d+)?|[eE][+-]?\d+)$`)
	durRe   = regexp.MustCompile(`^(\d+(\.\d+)?(ns|us|µs|μs|ms|s|m|h))+$`)
)

// Parse reads a whole script from r. name is used in error positions. Every
// error is an *Error wrapping ErrSyntax, except a read error from r, which is
// returned wrapped.
func Parse(name string, r io.Reader) (*Script, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxSize+1))
	if err != nil {
		return nil, fmt.Errorf("script: read %s: %w", name, err)
	}
	if len(data) > MaxSize {
		return nil, Errorf(name, Pos{Line: 1, Col: 1}, ErrSyntax, "script larger than %d bytes", MaxSize)
	}
	src := string(data)
	if !utf8.ValidString(src) {
		return nil, invalidUTF8(name, src)
	}

	lines := strings.Split(src, "\n")
	sep := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == headerEnd {
			sep = i
			break
		}
	}
	s := &Script{Name: name}
	bodyLine := 1
	body := src
	if sep >= 0 {
		props, err := parseHeader(name, lines[:sep])
		if err != nil {
			return nil, err
		}
		s.Props = props
		bodyLine = sep + 2
		body = strings.Join(lines[sep+1:], "\n")
	}
	p := &parser{name: name, lx: lexer{src: body, line: bodyLine, col: 1}}
	nodes, err := p.parseBody()
	if err != nil {
		return nil, err
	}
	s.Body = nodes
	return s, nil
}

func invalidUTF8(name, src string) error {
	line, col := 1, 1
	for i := 0; i < len(src); {
		r, size := utf8.DecodeRuneInString(src[i:])
		if r == utf8.RuneError && size == 1 {
			break
		}
		if r == '\n' {
			line, col = line+1, 1
		} else {
			col++
		}
		i += size
	}
	return Errorf(name, Pos{Line: line, Col: col}, ErrSyntax, "invalid UTF-8")
}

// runeCol returns the 1-based rune column of byte offset off in line.
func runeCol(line string, off int) int { return utf8.RuneCountInString(line[:off]) + 1 }

func parseHeader(name string, lines []string) ([]Prop, error) {
	var props []Prop
	seen := make(map[string]int)
	for i, raw := range lines {
		ln := i + 1
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		start := strings.Index(line, trimmed)
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return nil, Errorf(name, Pos{ln, runeCol(line, start)}, ErrSyntax, "expected 'name = value' before the '---' line")
		}
		key := strings.TrimSpace(line[:eq])
		if !keyRe.MatchString(key) {
			return nil, Errorf(name, Pos{ln, runeCol(line, start)}, ErrSyntax, "invalid property name %q", key)
		}
		if prev, dup := seen[key]; dup {
			return nil, Errorf(name, Pos{ln, runeCol(line, start)}, ErrSyntax, "property %q already set on line %d", key, prev)
		}
		seen[key] = ln
		rest := line[eq+1:]
		value := strings.TrimSpace(rest)
		vcol := runeCol(line, eq+1+strings.Index(rest, value))
		if value == "" {
			return nil, Errorf(name, Pos{ln, runeCol(line, eq) + 1}, ErrSyntax, "property %q has an empty value", key)
		}
		prop := Prop{Pos: Pos{ln, runeCol(line, start)}, Key: key}
		if strings.HasPrefix(value, "sweep(") {
			sw, err := parseSweep(name, Pos{ln, vcol}, value)
			if err != nil {
				return nil, err
			}
			prop.Sweep = sw
		} else {
			prop.Value = value
		}
		props = append(props, prop)
	}
	return props, nil
}

func parseSweep(name string, pos Pos, value string) (*Sweep, error) {
	if !strings.HasSuffix(value, ")") {
		return nil, Errorf(name, pos, ErrSyntax, "sweep must end with ')'")
	}
	inner := value[len("sweep(") : len(value)-1]
	colon := strings.IndexByte(inner, ':')
	if colon < 0 {
		return nil, Errorf(name, pos, ErrSyntax, "sweep needs 'column: v1, v2, ...'")
	}
	col := strings.TrimSpace(inner[:colon])
	if !keyRe.MatchString(col) {
		return nil, Errorf(name, pos, ErrSyntax, "invalid sweep column %q", col)
	}
	sw := &Sweep{Column: col}
	for v := range strings.SplitSeq(inner[colon+1:], ",") {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil, Errorf(name, pos, ErrSyntax, "sweep %q has an empty value", col)
		}
		if strings.ContainsAny(v, "()") {
			return nil, Errorf(name, pos, ErrSyntax, "sweep value %q contains a parenthesis", v)
		}
		sw.Values = append(sw.Values, v)
	}
	return sw, nil
}

// ---- lexer ----

type tokKind uint8

const (
	tEOF tokKind = iota
	tIdent
	tNumber
	tString
	tPunct
	tPropRef
)

type token struct {
	kind tokKind
	text string // ident, number, raw quoted string, punct char, or property name
	pos  Pos
	end  Pos // position just after the token
}

type lexer struct {
	src  string
	off  int
	line int
	col  int
}

func (l *lexer) peekRune() (rune, int) {
	if l.off >= len(l.src) {
		return -1, 0
	}
	return utf8.DecodeRuneInString(l.src[l.off:])
}

func (l *lexer) advance() rune {
	r, size := l.peekRune()
	l.off += size
	if r == '\n' {
		l.line, l.col = l.line+1, 1
	} else {
		l.col++
	}
	return r
}

func (l *lexer) here() Pos { return Pos{l.line, l.col} }

func isIdentStart(r rune) bool { return r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') }
func isDigit(r rune) bool      { return r >= '0' && r <= '9' }
func isIdentPart(r rune) bool  { return isIdentStart(r) || isDigit(r) }

func (l *lexer) next(name string) (token, error) {
	for {
		r, _ := l.peekRune()
		switch r {
		case -1:
			return token{kind: tEOF, pos: l.here(), end: l.here()}, nil
		case ' ', '\t', '\n', '\r':
			l.advance()
			continue
		case '#':
			for r, _ = l.peekRune(); r != -1 && r != '\n'; r, _ = l.peekRune() {
				l.advance()
			}
			continue
		}
		break
	}
	start := l.here()
	from := l.off
	r, _ := l.peekRune()
	switch {
	case isIdentStart(r):
		for r, _ = l.peekRune(); isIdentPart(r); r, _ = l.peekRune() {
			l.advance()
		}
		return token{kind: tIdent, text: l.src[from:l.off], pos: start, end: l.here()}, nil
	case isDigit(r):
		prev := rune(0)
		for {
			r, _ = l.peekRune()
			ok := isIdentPart(r) || r == '.' || r == 'µ' || r == 'μ' ||
				((r == '+' || r == '-') && (prev == 'e' || prev == 'E'))
			if !ok {
				break
			}
			prev = l.advance()
		}
		return token{kind: tNumber, text: l.src[from:l.off], pos: start, end: l.here()}, nil
	case r == '"':
		l.advance()
		for {
			r, _ = l.peekRune()
			switch r {
			case -1, '\n':
				return token{}, Errorf(name, start, ErrSyntax, "unterminated string")
			case '\\':
				l.advance()
				if r2, _ := l.peekRune(); r2 == -1 || r2 == '\n' {
					return token{}, Errorf(name, start, ErrSyntax, "unterminated string")
				}
				l.advance()
				continue
			}
			l.advance()
			if r == '"' {
				break
			}
		}
		text := l.src[from:l.off]
		if _, err := strconv.Unquote(text); err != nil {
			return token{}, Errorf(name, start, ErrSyntax, "invalid string literal %s", text)
		}
		return token{kind: tString, text: text, pos: start, end: l.here()}, nil
	case r == '$':
		l.advance()
		if r2, _ := l.peekRune(); r2 != '{' {
			return token{}, Errorf(name, start, ErrSyntax, "expected '{' after '$'")
		}
		l.advance()
		kfrom := l.off
		for r, _ = l.peekRune(); r != -1 && r != '}' && r != '\n'; r, _ = l.peekRune() {
			l.advance()
		}
		if r != '}' {
			return token{}, Errorf(name, start, ErrSyntax, "unterminated '${'")
		}
		key := l.src[kfrom:l.off]
		l.advance()
		if !keyRe.MatchString(key) {
			return token{}, Errorf(name, start, ErrSyntax, "invalid property name %q in '${...}'", key)
		}
		return token{kind: tPropRef, text: key, pos: start, end: l.here()}, nil
	case strings.ContainsRune("{}[]>():,-&*/", r):
		l.advance()
		return token{kind: tPunct, text: string(r), pos: start, end: l.here()}, nil
	case r == '=':
		return token{}, Errorf(name, start, ErrSyntax, "unexpected '='; property lines must precede a '---' line")
	default:
		return token{}, Errorf(name, start, ErrSyntax, "unexpected character %q", r)
	}
}

// ---- parser ----

type parser struct {
	name string
	lx   lexer
	tok  token
	has  bool
}

func (p *parser) peek() (token, error) {
	if !p.has {
		t, err := p.lx.next(p.name)
		if err != nil {
			return token{}, err
		}
		p.tok, p.has = t, true
	}
	return p.tok, nil
}

func (p *parser) take() (token, error) {
	t, err := p.peek()
	p.has = false
	return t, err
}

func (p *parser) errf(pos Pos, format string, args ...any) error {
	return Errorf(p.name, pos, ErrSyntax, format, args...)
}

func isPunct(t token, s string) bool { return t.kind == tPunct && t.text == s }

func (p *parser) parseBody() ([]Node, error) {
	nodes, closer, err := p.parseItems(0, false)
	if err != nil {
		return nil, err
	}
	if closer.kind != tEOF {
		return nil, p.errf(closer.pos, "unexpected '%s' with no open sequence", closer.text)
	}
	return nodes, nil
}

// parseItems parses items until a closer or EOF, which it consumes and
// returns.
func (p *parser) parseItems(depth int, parallel bool) ([]Node, token, error) {
	var nodes []Node
	for {
		t, err := p.peek()
		if err != nil {
			return nil, token{}, err
		}
		if t.kind == tEOF || isPunct(t, "}") || isPunct(t, "]") || isPunct(t, ">") {
			p.has = false
			return nodes, t, nil
		}
		n, err := p.parseItem(depth, parallel)
		if err != nil {
			return nil, token{}, err
		}
		nodes = append(nodes, n)
	}
}

func (p *parser) parseItem(depth int, parallel bool) (Node, error) {
	t, err := p.take()
	if err != nil {
		return nil, err
	}
	disabled := false
	if isPunct(t, "-") {
		disabled = true
		dash := t
		if t, err = p.take(); err != nil {
			return nil, err
		}
		if isPunct(t, "-") {
			return nil, p.errf(t.pos, "doubled '-'")
		}
		if t.kind != tIdent && !isPunct(t, "{") && !isPunct(t, "[") {
			return nil, p.errf(dash.pos, "'-' must precede a task or sequence")
		}
	}
	var n Node
	var bg *bool
	switch {
	case t.kind == tIdent:
		task, err := p.parseTask(t)
		if err != nil {
			return nil, err
		}
		task.Disabled = disabled
		if nt, err := p.peek(); err != nil {
			return nil, err
		} else if isPunct(nt, ":") {
			return nil, p.errf(nt.pos, "repetition is allowed only after a sequence closer")
		}
		n, bg = task, &task.Background
	case isPunct(t, "{") || isPunct(t, "["):
		seq, err := p.parseSequence(t, depth+1)
		if err != nil {
			return nil, err
		}
		seq.Disabled = disabled
		n, bg = seq, &seq.Background
	default:
		return nil, p.errf(t.pos, "unexpected %s", describe(t))
	}
	nt, err := p.peek()
	if err != nil {
		return nil, err
	}
	if isPunct(nt, "&") {
		if parallel {
			return nil, p.errf(nt.pos, "'&' is not allowed inside a parallel sequence")
		}
		p.has = false
		*bg = true
	}
	return n, nil
}

func describe(t token) string {
	switch t.kind {
	case tEOF:
		return "end of script"
	case tPunct:
		return "'" + t.text + "'"
	case tPropRef:
		return "'${" + t.text + "}'"
	default:
		return strconv.Quote(t.text)
	}
}

func (p *parser) parseTask(nameTok token) (*Task, error) {
	task := &Task{Pos: nameTok.pos, Name: nameTok.text}
	t, err := p.peek()
	if err != nil {
		return nil, err
	}
	if !isPunct(t, "(") {
		return task, nil
	}
	p.has = false
	seen := make(map[string]bool)
	for first := true; ; first = false {
		t, err = p.take()
		if err != nil {
			return nil, err
		}
		if isPunct(t, ")") && first {
			return task, nil
		}
		if t.kind != tIdent {
			return nil, p.errf(t.pos, "expected a parameter name, found %s", describe(t))
		}
		key := t
		if seen[key.text] {
			return nil, p.errf(key.pos, "parameter %q given twice", key.text)
		}
		seen[key.text] = true
		if t, err = p.take(); err != nil {
			return nil, err
		}
		if !isPunct(t, ":") {
			return nil, p.errf(t.pos, "expected ':' after parameter %q", key.text)
		}
		lit, err := p.parseLiteral()
		if err != nil {
			return nil, err
		}
		task.Params = append(task.Params, Param{Pos: key.pos, Key: key.text, Value: lit})
		if t, err = p.take(); err != nil {
			return nil, err
		}
		if isPunct(t, ")") {
			return task, nil
		}
		if !isPunct(t, ",") {
			return nil, p.errf(t.pos, "expected ',' or ')', found %s", describe(t))
		}
	}
}

func (p *parser) parseLiteral() (Literal, error) {
	t, err := p.take()
	if err != nil {
		return Literal{}, err
	}
	neg := ""
	if isPunct(t, "-") {
		dash := t
		if t, err = p.take(); err != nil {
			return Literal{}, err
		}
		if t.kind != tNumber || t.pos != dash.end {
			return Literal{}, p.errf(dash.pos, "'-' must be followed directly by a number")
		}
		neg = "-"
	}
	switch t.kind {
	case tString:
		return Literal{Kind: LitString, Text: t.text}, nil
	case tIdent:
		if t.text == "true" || t.text == "false" {
			return Literal{Kind: LitBool, Text: t.text}, nil
		}
		return Literal{}, p.errf(t.pos, "unquoted value %q; quote strings", t.text)
	case tNumber:
		lit, msg := classifyNumber(neg + t.text)
		if msg != "" {
			return Literal{}, p.errf(t.pos, "%s", msg)
		}
		return lit, nil
	default:
		return Literal{}, p.errf(t.pos, "expected a value, found %s", describe(t))
	}
}

// classifyNumber types a number token, optionally prefixed with "-", or
// returns an error message. Durations cannot be negative.
func classifyNumber(text string) (Literal, string) {
	unsigned := strings.TrimPrefix(text, "-")
	switch {
	case intRe.MatchString(unsigned):
		if _, err := strconv.ParseInt(text, 10, 64); err != nil {
			return Literal{}, fmt.Sprintf("integer %s out of range", text)
		}
		return Literal{Kind: LitInt, Text: text}, ""
	case floatRe.MatchString(unsigned):
		if _, err := strconv.ParseFloat(text, 64); err != nil {
			return Literal{}, fmt.Sprintf("float %s out of range", text)
		}
		return Literal{Kind: LitFloat, Text: text}, ""
	case durRe.MatchString(unsigned):
		if unsigned != text {
			return Literal{}, fmt.Sprintf("negative duration %s", text)
		}
		if _, err := time.ParseDuration(text); err != nil {
			return Literal{}, fmt.Sprintf("duration %s out of range", text)
		}
		return Literal{Kind: LitDuration, Text: text}, ""
	default:
		return Literal{}, fmt.Sprintf("malformed number %q", text)
	}
}

func (p *parser) parseSequence(open token, depth int) (*Sequence, error) {
	if depth > MaxDepth {
		return nil, p.errf(open.pos, "sequences nested deeper than %d", MaxDepth)
	}
	seq := &Sequence{Pos: open.pos, Parallel: open.text == "["}
	t, err := p.peek()
	if err != nil {
		return nil, err
	}
	if t.kind == tString {
		p.has = false
		label, _ := strconv.Unquote(t.text) // the lexer validated the literal
		if label == "" {
			return nil, p.errf(t.pos, "empty sequence label")
		}
		seq.Label = label
	}
	children, closer, err := p.parseItems(depth, seq.Parallel)
	if err != nil {
		return nil, err
	}
	switch {
	case closer.kind == tEOF:
		return nil, p.errf(open.pos, "'%s' is never closed", open.text)
	case closer.text == ">":
		seq.NoChildRecords = true
	case (closer.text == "}") != (open.text == "{"):
		return nil, p.errf(closer.pos, "'%s' opened at %d:%d is closed by '%s'", open.text, open.pos.Line, open.pos.Col, closer.text)
	}
	seq.Children = children
	t, err = p.peek()
	if err != nil {
		return nil, err
	}
	if !isPunct(t, ":") {
		return seq, nil
	}
	p.has = false
	if seq.Repeat, err = p.parseRepeat(); err != nil {
		return nil, err
	}
	return seq, nil
}

func (p *parser) parseRepeat() (Repeat, error) {
	var rep Repeat
	t, err := p.take()
	if err != nil {
		return rep, err
	}
	switch {
	case isPunct(t, "*"):
		rep.Kind = RepeatExhaust
	case t.kind == tPropRef:
		rep.Kind, rep.Prop = RepeatProp, t.text
	case t.kind == tNumber:
		lit, msg := classifyNumber(t.text)
		switch {
		case msg != "":
			return rep, p.errf(t.pos, "%s", msg)
		case lit.Kind == LitInt:
			n, _ := lit.Int() // classifyNumber checked the range
			rep.Kind, rep.Times = RepeatTimes, n
		case lit.Kind == LitDuration:
			rep.Kind, rep.For = RepeatFor, lit
		default:
			return rep, p.errf(t.pos, "repetition count must be an integer, a duration, '*' or '${name}'")
		}
	default:
		return rep, p.errf(t.pos, "expected a repetition count, found %s", describe(t))
	}
	if t, err = p.peek(); err != nil {
		return rep, err
	}
	if !isPunct(t, ":") {
		return rep, nil
	}
	p.has = false
	if t, err = p.take(); err != nil {
		return rep, err
	}
	if t.kind != tNumber {
		return rep, p.errf(t.pos, "expected a rate, found %s", describe(t))
	}
	lit, msg := classifyNumber(t.text)
	if msg != "" || (lit.Kind != LitInt && lit.Kind != LitFloat) {
		return rep, p.errf(t.pos, "rate must be a number, found %q", t.text)
	}
	if v, _ := lit.Float(); v <= 0 {
		return rep, p.errf(t.pos, "rate must be positive")
	}
	rate := &Rate{Value: lit}
	if t, err = p.peek(); err != nil {
		return rep, err
	}
	if isPunct(t, "/") {
		p.has = false
		if t, err = p.take(); err != nil {
			return rep, err
		}
		switch {
		case t.kind == tIdent && t.text == "s":
		case t.kind == tIdent && t.text == "min":
			rate.PerMinute = true
		default:
			return rep, p.errf(t.pos, "rate unit must be 's' or 'min', found %s", describe(t))
		}
	}
	rep.Rate = rate
	return rep, nil
}
