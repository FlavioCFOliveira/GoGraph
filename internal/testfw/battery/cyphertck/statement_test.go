package cyphertck_test

import (
	"slices"
	"strconv"
	"strings"
)

// The statements of the TCK as the rewrites see them: tokens, each with the part it
// plays, and the clauses they form. Text a rewrite does not touch stays as the
// scenario writes it. Nothing here comes from the engine's parser or semantic
// analysis, whose mistakes a rewrite would repeat.

type kind uint8

const (
	space    kind = iota // blanks and comments
	word                 // a keyword, or a name that is no variable
	variable             // a name that stands for a value
	typeName             // a label or relationship type
	param
	number
	text // a string literal
	op
)

type token struct {
	kind kind
	s    string
	// depth is the number of brackets open around the token; a bracket counts as
	// inside itself. rel marks a token inside the brackets of a relationship pattern.
	depth int
	rel   bool
}

func (t token) is(s string) bool { return t.kind != text && strings.EqualFold(t.s, s) }

// name is the name a word, variable or type writes, without its backticks.
func (t token) name() string { return strings.Trim(t.s, "`") }

// keywords are the reserved words of openCypher 9, and those of its clauses that a
// scenario never uses as a variable.
var keywords = strings.Fields("ALL ASC ASCENDING BY CREATE DELETE DESC DESCENDING DETACH EXISTS LIMIT MATCH MERGE ON OPTIONAL ORDER REMOVE " +
	"RETURN SET SKIP WHERE WITH UNION UNWIND AND AS CONTAINS DISTINCT ENDS IN IS NOT OR STARTS XOR CASE ELSE END THEN WHEN NULL TRUE FALSE CALL YIELD")

func isKeyword(s string) bool { return slices.Contains(keywords, strings.ToUpper(s)) }

func letter(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

// lex splits q; the tokens written one after the other are q.
func lex(q string) []token {
	var out []token
	add := func(k kind, n int) {
		out = append(out, token{kind: k, s: q[:n]})
		q = q[n:]
	}
	run := func(from int, f func(byte) bool) int {
		for from < len(q) && f(q[from]) {
			from++
		}
		return from
	}
	name := func(c byte) bool { return letter(c) || digit(c) }
	for q != "" {
		c := q[0]
		switch {
		case strings.HasPrefix(q, "//"):
			n := strings.IndexByte(q, '\n')
			if n < 0 {
				n = len(q)
			}
			add(space, n)
		case strings.HasPrefix(q, "/*"):
			add(space, strings.Index(q, "*/")+2)
		case strings.IndexByte(" \t\r\n", c) >= 0:
			add(space, run(0, func(c byte) bool { return strings.IndexByte(" \t\r\n", c) >= 0 }))
		case c == '\'' || c == '"':
			n := 1
			for q[n] != c {
				if q[n] == '\\' {
					n++
				}
				n++
			}
			add(text, n+1)
		case c == '`':
			add(word, strings.IndexByte(q[1:], '`')+2)
		case c == '$':
			add(param, run(1, name))
		case letter(c):
			add(word, run(0, name))
		case digit(c) || c == '.' && len(q) > 1 && digit(q[1]) && !afterValue(out):
			add(number, numberLen(q))
		default:
			n := 1
			for _, two := range []string{"..", "<=", ">=", "<>", "=~", "+="} {
				if strings.HasPrefix(q, two) {
					n = 2
				}
			}
			add(op, n)
		}
	}
	classify(out)
	return out
}

// afterValue reports whether a '.' after out reads a property or ends a range.
func afterValue(out []token) bool {
	if len(out) == 0 {
		return false
	}
	t := out[len(out)-1]
	return t.kind == word && !isKeyword(t.s) || t.kind == param || t.s == ")" || t.s == "]" || t.s == "}"
}

func numberLen(q string) int {
	if len(q) > 1 && q[0] == '0' && strings.IndexByte("xXoO", q[1]) >= 0 {
		n := 2
		for n < len(q) && (digit(q[n]) || letter(q[n])) {
			n++
		}
		return n
	}
	n := 0
	digits := func() {
		for n < len(q) && digit(q[n]) {
			n++
		}
	}
	digits()
	if n+1 < len(q) && q[n] == '.' && digit(q[n+1]) {
		n++
		digits()
	}
	if n < len(q) && (q[n] == 'e' || q[n] == 'E') {
		m := n + 1
		if m < len(q) && (q[m] == '-' || q[m] == '+') {
			m++
		}
		if m < len(q) && digit(q[m]) {
			n = m
			digits()
		}
	}
	return n
}

// prev and next return the token beside i that is no space, or an empty one.
func prev(ts []token, i int) token {
	for i--; i >= 0; i-- {
		if ts[i].kind != space {
			return ts[i]
		}
	}
	return token{}
}

func next(ts []token, i int) token {
	for i++; i < len(ts); i++ {
		if ts[i].kind != space {
			return ts[i]
		}
	}
	return token{}
}

func (t token) opens() bool {
	return t.kind == op && (t.s == "(" || t.s == "[" || t.s == "{")
}

func (t token) closes() bool {
	return t.kind == op && (t.s == ")" || t.s == "]" || t.s == "}")
}

// bracket is an open bracket.
type bracket struct {
	s   string
	rel bool // that of a relationship pattern
	// asMap: a map; then the next name is a key, or a value begins, after its ':'.
	asMap, key, value bool
}

// classify sets the depth of the tokens and tells names apart.
func classify(ts []token) {
	open := []*bracket{{}}
	for i := range ts {
		t := &ts[i]
		in := open[len(open)-1]
		if t.kind == space {
			t.depth = len(open) - 1
			continue
		}
		if t.closes() && len(open) > 1 {
			t.depth, t.rel = len(open)-1, in.rel
			open = open[:len(open)-1]
			continue
		}
		before := prev(ts, i)
		if t.opens() {
			in.value = false
			in = &bracket{s: t.s, rel: t.s == "[" && before.s == "-" || t.s != "[" && in.rel, asMap: t.s == "{" && opensMap(ts, i)}
			in.key = in.asMap
			open = append(open, in)
		}
		t.depth = len(open) - 1
		t.rel = in.rel && (in.s != "{" || t.kind == op) // the values of a property map are not the pattern's
		switch {
		case t.s == ":" && in.key:
			in.key, in.value = false, true
			continue
		case t.s == "," && in.asMap:
			in.key = true
		case t.kind == word:
			t.kind = role(ts, i, in)
		}
		in.value = false
	}
}

// role returns the part the name at i plays, inside the bracket in.
func role(ts []token, i int, in *bracket) kind {
	t, before, after := ts[i], prev(ts, i), next(ts, i)
	switch {
	case in.key, before.s == ".":
		return word
	case before.s == ":" && !in.value, before.s == "|" && t.rel:
		return typeName
	case after.s == "(", after.s == "." && call(ts, i), isKeyword(t.s), before.is("CALL"):
		return word
	}
	return variable
}

// opensMap reports whether the '{' at i opens a map, not a subquery: a key and a ':'
// follow it, or nothing.
func opensMap(ts []token, i int) bool {
	rest := slices.DeleteFunc(slices.Clone(ts[i+1:min(i+8, len(ts))]), func(t token) bool { return t.kind == space })
	return len(rest) > 1 && (rest[0].s == "}" || rest[0].kind == word && rest[1].s == ":")
}

// call reports whether the dotted name at i ends in a call, like date.truncate(...).
func call(ts []token, i int) bool {
	for i+2 < len(ts) && ts[i+1].s == "." && ts[i+2].kind != op {
		i += 2
	}
	return next(ts, i).s == "("
}

func join(ts []token) string {
	var b strings.Builder
	for _, t := range ts {
		b.WriteString(t.s)
	}
	return b.String()
}

// clause is one clause of a statement, with the tokens from its keyword to the next
// clause. WHERE, ORDER BY, SKIP and LIMIT belong to the clause they follow.
type clause struct {
	name string // MATCH, OPTIONAL MATCH, WITH, ...
	ts   []token
}

// clauses splits a statement; nil when it holds a UNION or a CALL, which the rewrites
// of clauses leave alone.
func clauses(q string) []clause {
	ts := lex(strings.TrimRight(strings.TrimSpace(q), ";"))
	var out []clause
	for i, t := range ts {
		name := strings.ToUpper(t.s)
		before := prev(ts, i)
		start := t.kind == word && t.depth == 0 && before.s != "." && !before.is("AS") && !before.is("ON")
		switch name {
		case "UNION", "CALL":
			if start {
				return nil
			}
		case "MATCH", "CREATE", "MERGE", "UNWIND", "RETURN", "REMOVE":
			start = start && (name != "MATCH" || !before.is("OPTIONAL"))
		case "OPTIONAL":
			name = "OPTIONAL MATCH"
		case "WITH":
			start = start && !before.is("STARTS") && !before.is("ENDS")
		case "DELETE":
			start = start && !before.is("DETACH")
		case "DETACH":
			name = "DELETE"
		case "SET":
			start = start && !actionSet(ts, i)
		default:
			start = false
		}
		if start {
			out = append(out, clause{name: name})
		}
		if len(out) == 0 {
			if t.kind != space {
				return nil
			}
			continue
		}
		c := &out[len(out)-1]
		c.ts = append(c.ts, t)
	}
	return out
}

// actionSet reports whether the SET at i is that of an ON CREATE or ON MATCH.
func actionSet(ts []token, i int) bool {
	for i--; i >= 0; i-- {
		if ts[i].kind != space {
			return prev(ts, i).is("ON")
		}
	}
	return false
}

func write(cs []clause) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = strings.TrimSpace(join(c.ts))
	}
	return strings.Join(parts, "\n")
}

// find returns the index of the first token s of the clause outside brackets, or -1.
func (c *clause) find(s string) int {
	return slices.IndexFunc(c.ts, func(t token) bool { return t.kind == word && t.depth == 0 && t.is(s) })
}

// where returns the predicate of the clause, without its keyword, and the tokens
// before it; pred is nil when there is none.
func (c *clause) where() (head, pred []token) {
	i := c.find("WHERE")
	if i < 0 {
		return c.ts, nil
	}
	return c.ts[:i], c.ts[i+1:]
}

// setWhere replaces the predicate; an empty one removes the WHERE.
func (c *clause) setWhere(pred string) {
	head, _ := c.where()
	s := strings.TrimSpace(join(head))
	if pred != "" {
		s += "\nWHERE " + strings.TrimSpace(pred)
	}
	c.ts = lex(s)
}

// and adds a condition to the predicate.
func (c *clause) and(cond string) {
	if _, old := c.where(); old != nil {
		cond = "(" + strings.TrimSpace(join(old)) + "\n) AND " + cond
	}
	c.setWhere(cond)
}

// item is one projected expression of a WITH or RETURN.
type item struct {
	ts    []token
	expr  string
	alias string // the name it has afterwards; empty for an unnamed column
}

// projection is a WITH or RETURN, split.
type projection struct {
	distinct, star bool
	items          []item
	order          [][]token // the keys of ORDER BY, their direction included
	cut            bool      // SKIP or LIMIT
	tail           []token   // from ORDER BY, SKIP, LIMIT or WHERE on
}

func (c *clause) projection() projection {
	var p projection
	end := len(c.ts)
	for _, k := range []string{"ORDER", "SKIP", "LIMIT", "WHERE"} {
		if i := c.find(k); i >= 0 {
			end = min(end, i)
			p.cut = p.cut || k == "SKIP" || k == "LIMIT"
		}
	}
	p.tail = c.ts[end:]
	body := c.ts[1:end]
	if i := c.find("DISTINCT"); i >= 0 && i < end {
		p.distinct = true
		body = c.ts[i+1 : end]
	}
	for _, ts := range split(body) {
		it := item{ts: ts, expr: strings.TrimSpace(join(ts))}
		if it.expr == "*" {
			p.star = true
			continue
		}
		if i := slices.IndexFunc(ts, func(t token) bool { return t.depth == 0 && t.kind == word && t.is("AS") }); i >= 0 {
			it.expr, it.alias = strings.TrimSpace(join(ts[:i])), next(ts, i).name()
		} else if vs := variables(ts); len(vs) == 1 && vs[0] == strings.Trim(it.expr, "`") {
			it.alias = vs[0]
		}
		p.items = append(p.items, it)
	}
	if i := c.find("ORDER"); i >= 0 {
		stop := len(c.ts)
		for _, k := range []string{"SKIP", "LIMIT", "WHERE"} {
			if j := c.find(k); j > i {
				stop = min(stop, j)
			}
		}
		by := i + 1 + slices.IndexFunc(c.ts[i+1:], func(t token) bool { return t.is("BY") })
		p.order = split(c.ts[by+1 : stop])
	}
	return p
}

var aggregateNames = strings.Fields("COUNT SUM AVG MIN MAX COLLECT STDEV STDEVP PERCENTILECONT PERCENTILEDISC")

// linear reports whether the rows the projection gives for a bag of rows are those it
// gives for its parts, taken together.
func (p *projection) linear() bool {
	return !p.distinct && !p.cut && !slices.ContainsFunc(p.items, func(it item) bool {
		return slices.ContainsFunc(it.ts, func(t token) bool { return t.kind == word && slices.Contains(aggregateNames, strings.ToUpper(t.s)) })
	})
}

// split cuts tokens at the commas outside brackets.
func split(ts []token) [][]token {
	if len(ts) == 0 {
		return nil
	}
	base := ts[0].depth
	if ts[0].opens() {
		base--
	}
	var out [][]token
	from := 0
	for i, t := range ts {
		if t.s == "," && t.depth == base {
			out = append(out, ts[from:i])
			from = i + 1
		}
	}
	return append(out, ts[from:])
}

// variables returns the names of the variables of ts, each once, in order.
func variables(ts []token) []string {
	var out []string
	for _, t := range ts {
		if t.kind == variable && !slices.Contains(out, t.name()) {
			out = append(out, t.name())
		}
	}
	return out
}

// ─── patterns ───────────────────────────────────────────────────────────────

// element is a node or a relationship of a pattern.
type element struct {
	name  string  // its variable, or empty
	mid   string  // labels or types
	props []token // the property map, its braces included
	// Of a relationship:
	in, out bool // arrow heads
	varlen  bool
	length  string // the range, with its '*'
	lo, hi  int    // -1: open
}

// part is one path of a pattern: node, relationship, node, ...
type part struct {
	name  string
	elems []*element
}

// pattern returns the parts of a MATCH, or nil when it holds a form this file does
// not take apart (shortestPath, a parameter for a property map).
func (c *clause) pattern() []*part {
	head, _ := c.where()
	i := slices.IndexFunc(head, func(t token) bool { return t.is("MATCH") })
	var out []*part
	for _, ts := range split(head[i+1:]) {
		p := parsePart(ts)
		if p == nil {
			return nil
		}
		out = append(out, p)
	}
	return out
}

func parsePart(ts []token) *part {
	ts = slices.DeleteFunc(slices.Clone(ts), func(t token) bool { return t.kind == space })
	p := &part{}
	if len(ts) > 1 && ts[1].s == "=" {
		p.name, ts = ts[0].name(), ts[2:]
	}
	body := func() *element { // the bracket ts begins with
		n := 1
		for ts[n].depth != ts[0].depth || !ts[n].closes() {
			n++
		}
		e := parseElement(ts[1:n])
		ts = ts[n+1:]
		return e
	}
	accept := func(s string) bool {
		if len(ts) > 0 && ts[0].s == s {
			ts = ts[1:]
			return true
		}
		return false
	}
	for {
		if len(ts) == 0 || ts[0].s != "(" {
			return nil
		}
		n := body()
		if n == nil {
			return nil
		}
		p.elems = append(p.elems, n)
		if len(ts) == 0 {
			return p
		}
		in := accept("<")
		if !accept("-") {
			return nil
		}
		r := &element{}
		if len(ts) > 0 && ts[0].s == "[" {
			if r = body(); r == nil {
				return nil
			}
		}
		if !accept("-") {
			return nil
		}
		r.in, r.out = in, accept(">")
		p.elems = append(p.elems, r)
	}
}

func parseElement(ts []token) *element {
	e := &element{}
	if len(ts) > 0 && ts[0].kind == variable {
		e.name, ts = ts[0].name(), ts[1:]
	}
	for len(ts) > 0 && ts[0].s != "{" && ts[0].s != "*" {
		if ts[0].kind != typeName && ts[0].s != ":" && ts[0].s != "|" {
			return nil
		}
		e.mid += ts[0].s
		ts = ts[1:]
	}
	if len(ts) > 0 && ts[0].s == "*" {
		e.varlen, e.lo, e.hi = true, 1, -1
		n := 1
		for n < len(ts) && ts[n].s != "{" {
			n++
		}
		e.length = join(ts[:n])
		lo, hi, isRange := strings.Cut(e.length[1:], "..")
		if v, err := strconv.Atoi(lo); err == nil {
			e.lo = v
			if !isRange {
				e.hi = v
			}
		}
		if v, err := strconv.Atoi(hi); err == nil {
			e.hi = v
		}
		ts = ts[n:]
	}
	if len(ts) > 0 && ts[0].s != "{" {
		return nil
	}
	e.props = ts
	return e
}

func (e *element) inner() string {
	s := quote(e.name) + e.mid + e.length
	if len(e.props) > 0 {
		s += " " + spaced(e.props)
	}
	return s
}

// spaced writes tokens that lost their spaces.
func spaced(ts []token) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = t.s
		if i > 0 && t.kind != op && ts[i-1].kind != op {
			parts[i] = " " + t.s
		}
	}
	return strings.Join(parts, "")
}

func (p *part) String() string {
	var b strings.Builder
	if p.name != "" {
		b.WriteString(quote(p.name) + " = ")
	}
	for i, e := range p.elems {
		if i%2 == 0 {
			b.WriteString("(" + e.inner() + ")")
			continue
		}
		if e.in {
			b.WriteByte('<')
		}
		b.WriteString("-[" + e.inner() + "]-")
		if e.out {
			b.WriteByte('>')
		}
	}
	return b.String()
}

// setPattern writes ps as the pattern of a MATCH; its predicate stays.
func (c *clause) setPattern(ps []*part) {
	_, pred := c.where()
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	s := c.name + " " + strings.Join(parts, ", ")
	if pred != nil {
		s += "\nWHERE " + strings.TrimSpace(join(pred))
	}
	c.ts = lex(s)
}

// quote writes a name, in backticks when it needs them.
func quote(name string) string {
	if name == "" {
		return ""
	}
	plain := letter(name[0]) && !isKeyword(name)
	for i := range len(name) {
		plain = plain && (letter(name[i]) || digit(name[i]))
	}
	if plain {
		return name
	}
	return "`" + name + "`"
}
