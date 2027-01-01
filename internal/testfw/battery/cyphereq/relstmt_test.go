package cyphereq_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
)

// The statements of the metamorphic relations. A variable is a *bind, the entity
// or value it stands for, not a name: names exist only in the text a printer
// writes. So a relation renames by printing again, and what refers to what never
// comes from the engine's parser or semantic analysis, whose mistakes it would
// repeat.

// bindKind is what a variable holds.
type bindKind uint8

const (
	nodeBind bindKind = iota
	relBind
	relsBind // the relationships of a variable-length pattern
	pathBind
	valueBind // an integer, a float or null
	boolBind
	nodesBind // a list of nodes in no fixed order
)

// bind is one variable.
type bind struct{ kind bindKind }

// ex is an expression; which fields mean something depends on op:
//
//	var b | lit s | prop a[0].s | fn s(a...) | agg s(a...) | bin a[0] s a[1]
//	not a[0] | null a[0] | notnull a[0] | list a... | label a[0]:s
//	lc [local IN src WHERE pred | proj] | quant s(local IN src WHERE pred)
//	pc [pats WHERE pred | proj] | exists, count { MATCH pats WHERE pred }
type ex struct {
	op, s           string
	b, local        *bind
	a               []*ex
	src, pred, proj *ex
	pats            []*pathPat
	keep            bool // the shrinker leaves it: a check or a total order needs it
}

type propEq struct {
	key string
	e   *ex
}

// nodePat and relPat are pattern elements; bound marks a reference to a variable
// of an earlier clause, or of a scope around the pattern.
type nodePat struct {
	b     *bind
	label string
	props []propEq
	bound bool
}

type relPat struct {
	b      *bind
	typ    string
	props  []propEq
	dir    int // 1 →, -1 ←, 0 undirected
	varlen bool
	lo, hi int
	bound  bool
}

type pathPat struct {
	b     *bind
	nodes []*nodePat
	rels  []*relPat
}

type clauseKind uint8

const (
	matchClause clauseKind = iota
	optionalClause
	unwindClause
	withClause
	returnClause
)

// item is one projected column; b is its alias, nil for an unnamed RETURN column.
type item struct {
	e    *ex
	b    *bind
	path bool // the value pathValue describes
}

type sortKey struct {
	e    *ex
	desc bool
}

// clause is one clause. WITH * has star set and no item.
type clause struct {
	kind        clauseKind
	pats        []*pathPat
	where       *ex
	src         *ex
	b           *bind
	items       []*item
	distinct    bool
	star        bool
	order       []sortKey
	skip, limit int // -1: none
}

// stmt is a statement; its last clause is the RETURN.
type stmt struct{ clauses []*clause }

func (s *stmt) ret() *clause { return s.clauses[len(s.clauses)-1] }

func ref(b *bind) *ex                        { return &ex{op: "var", b: b} }
func lit(s string) *ex                       { return &ex{op: "lit", s: s} }
func num(n int) *ex                          { return lit(strconv.Itoa(n)) }
func prop(b *bind, key string) *ex           { return &ex{op: "prop", s: key, a: []*ex{ref(b)}} }
func call(name string, args ...*ex) *ex      { return &ex{op: "fn", s: name, a: args} }
func binary(l *ex, op string, r *ex) *ex     { return &ex{op: "bin", s: op, a: []*ex{l, r}} }
func unary(op string, e *ex) *ex             { return &ex{op: op, a: []*ex{e}} }
func aggregate(name string, args ...*ex) *ex { return &ex{op: "agg", s: name, a: args} }

func conj(a, b *ex) *ex {
	if a == nil {
		return b
	}
	return binary(a, "AND", b)
}

// ─── copying and visiting ───────────────────────────────────────────────────

// mapEx returns a copy of e, f applied to each expression after its parts.
func mapEx(e *ex, f func(*ex) *ex) *ex {
	if e == nil {
		return nil
	}
	c := *e
	c.a = make([]*ex, len(e.a))
	for i, x := range e.a {
		c.a[i] = mapEx(x, f)
	}
	c.src, c.pred, c.proj, c.pats = mapEx(e.src, f), mapEx(e.pred, f), mapEx(e.proj, f), mapPats(e.pats, f)
	return f(&c)
}

func mapProps(ps []propEq, f func(*ex) *ex) []propEq {
	out := make([]propEq, len(ps))
	for i, p := range ps {
		out[i] = propEq{p.key, mapEx(p.e, f)}
	}
	return out
}

func mapPats(ps []*pathPat, f func(*ex) *ex) []*pathPat {
	out := make([]*pathPat, len(ps))
	for i, p := range ps {
		c := &pathPat{b: p.b}
		for _, n := range p.nodes {
			m := *n
			m.props = mapProps(n.props, f)
			c.nodes = append(c.nodes, &m)
		}
		for _, r := range p.rels {
			m := *r
			m.props = mapProps(r.props, f)
			c.rels = append(c.rels, &m)
		}
		out[i] = c
	}
	return out
}

func mapStmt(s *stmt, f func(*ex) *ex) *stmt {
	out := &stmt{}
	for _, c := range s.clauses {
		d := *c
		d.pats, d.where, d.src = mapPats(c.pats, f), mapEx(c.where, f), mapEx(c.src, f)
		d.items, d.order = nil, nil
		for _, it := range c.items {
			d.items = append(d.items, &item{mapEx(it.e, f), it.b, it.path})
		}
		for _, k := range c.order {
			d.order = append(d.order, sortKey{mapEx(k.e, f), k.desc})
		}
		out.clauses = append(out.clauses, &d)
	}
	return out
}

func clone(s *stmt) *stmt { return mapStmt(s, func(e *ex) *ex { return e }) }

// visitEx calls f for e and every expression inside it, patterns included.
func visitEx(e *ex, f func(*ex)) {
	mapEx(e, func(x *ex) *ex { f(x); return x })
}

// refs returns the variables the expressions refer to, those of patterns that are
// bound outside included.
func refs(es ...*ex) map[*bind]bool {
	out := map[*bind]bool{}
	for _, e := range es {
		visitEx(e, func(x *ex) {
			if x.op == "var" {
				out[x.b] = true
			}
			for _, p := range x.pats {
				for _, b := range patBinds(p) {
					out[b] = true
				}
			}
		})
	}
	return out
}

func patBinds(p *pathPat) []*bind {
	var out []*bind
	if p.b != nil {
		out = append(out, p.b)
	}
	for i, n := range p.nodes {
		if i > 0 && p.rels[i-1].b != nil {
			out = append(out, p.rels[i-1].b)
		}
		if n.b != nil {
			out = append(out, n.b)
		}
	}
	return out
}

// kept marks e and its parts for the shrinker to leave.
func kept(e *ex) *ex {
	return mapEx(e, func(x *ex) *ex { x.keep = true; return x })
}

func hasAgg(e *ex) bool {
	found := false
	visitEx(e, func(x *ex) { found = found || x.op == "agg" })
	return found
}

func (c *clause) aggregates() bool {
	return slices.ContainsFunc(c.items, func(it *item) bool { return hasAgg(it.e) })
}

// linear reports whether the rows c gives for a bag of rows are those it gives for
// its parts, taken together.
func (c *clause) linear() bool {
	return !c.distinct && !c.aggregates() && c.skip < 0 && c.limit < 0
}

// ─── printing ───────────────────────────────────────────────────────────────

// printer writes a statement and gives its variables names. Without r every
// variable has a name of its own. With r names come from a small pool, so a name is
// used again wherever Cypher lets it mean another variable: after a WITH dropped
// it, for an alias, and for the variable of a list comprehension or quantifier,
// which hides the outer one. It follows these rules itself:
//
//   - a name in a pattern that is visible there is a reference, so a new variable
//     of a pattern takes a name that is not visible;
//   - ORDER BY and WHERE of a projection read the new names first, then the old
//     ones, so no alias takes the name of an old variable they still read;
//   - the variable of a list comprehension takes any name its body does not read.
type printer struct {
	r      *rand.Rand
	env    map[*bind]string
	hidden map[string]bool // names a pattern must avoid beside those of env
	fresh  int
	before map[*bind]string // env at the RETURN
}

var errUnbound = errors.New("cyphereq: variable out of scope")

// errAmbiguous: in RETURN b.k AS x, x AS b ORDER BY b.k the key is spelled as the
// first column and also reads the alias b. No TCK scenario says which it is, and
// Neo4j 5.26 takes the column for a property and the alias for a function call. So it is
// with a WHERE that repeats a column: Neo4j 5.26 and GoGraph read the column (rmp #4165).
var errAmbiguous = errors.New("cyphereq: ORDER BY or WHERE repeats a column whose variable an alias hides")

var namePool = []string{"a", "b", "c", "x"}

// text writes s with names of their own (r nil) or from the pool.
func text(s *stmt, r *rand.Rand) (string, *printer, error) {
	p := &printer{r: r, env: map[*bind]string{}}
	var out []string
	var err error
	func() {
		defer func() {
			if x := recover(); x != nil {
				if e, ok := x.(error); ok && (errors.Is(e, errUnbound) || errors.Is(e, errAmbiguous)) {
					err = e
					return
				}
				panic(x)
			}
		}()
		for _, c := range s.clauses {
			out = append(out, p.clause(c))
		}
	}()
	return strings.Join(out, " "), p, err
}

func (p *printer) pick(avoid ...map[string]bool) string {
	free := func(n string) bool {
		return !slices.ContainsFunc(avoid, func(m map[string]bool) bool { return m[n] })
	}
	if p.r != nil && p.r.IntN(8) > 0 {
		names := slices.DeleteFunc(slices.Clone(namePool), func(n string) bool { return !free(n) })
		if len(names) > 0 {
			return names[p.r.IntN(len(names))]
		}
	}
	p.fresh++
	return "v" + strconv.Itoa(p.fresh)
}

func (p *printer) names() map[string]bool {
	out := map[string]bool{}
	for _, n := range p.env {
		out[n] = true
	}
	return out
}

// introduce names the variables of pats that are not visible and returns them.
func (p *printer) introduce(pats []*pathPat) []*bind {
	for _, pt := range pats {
		for _, n := range pt.nodes {
			if n.bound && p.env[n.b] == "" {
				panic(errUnbound)
			}
		}
		for _, r := range pt.rels {
			if r.bound && p.env[r.b] == "" {
				panic(errUnbound)
			}
		}
	}
	var out []*bind
	for _, pt := range pats {
		for _, b := range patBinds(pt) {
			if p.env[b] == "" {
				p.env[b] = p.pick(p.names(), p.hidden)
				out = append(out, b)
			}
		}
	}
	return out
}

func (p *printer) forget(bs []*bind) {
	for _, b := range bs {
		delete(p.env, b)
	}
}

func (p *printer) clause(c *clause) string {
	switch c.kind {
	case matchClause, optionalClause:
		p.introduce(c.pats)
		kw := "MATCH "
		if c.kind == optionalClause {
			kw = "OPTIONAL MATCH "
		}
		return kw + p.pats(c.pats) + p.where(c.where)
	case unwindClause:
		src := p.ex(c.src)
		p.env[c.b] = p.pick(p.names())
		return "UNWIND " + src + " AS " + p.env[c.b]
	}
	return p.projection(c)
}

func (p *printer) where(e *ex) string {
	if e == nil {
		return ""
	}
	return " WHERE " + p.ex(e)
}

func (p *printer) projection(c *clause) string {
	kw := "WITH "
	if c.kind == returnClause {
		kw = "RETURN "
		p.before = maps.Clone(p.env)
	}
	if c.star {
		if len(p.env) == 0 {
			panic(errUnbound)
		}
		return kw + "*" + p.where(c.where)
	}
	if c.distinct {
		kw += "DISTINCT "
	}
	cols, exprs := make([]string, len(c.items)), make([]string, len(c.items))
	projected := map[*bind]bool{}
	for i, it := range c.items {
		cols[i] = p.ex(it.e)
		exprs[i] = cols[i]
		if it.b != nil {
			projected[it.b] = true
		}
	}
	// What ORDER BY and WHERE still read from before the projection.
	tail := []*ex{c.where}
	for _, k := range c.order {
		tail = append(tail, k.e)
	}
	old := map[*bind]string{}
	taken := map[string]bool{}
	for b := range refs(tail...) {
		if n := p.env[b]; n != "" && !projected[b] {
			if c.distinct || c.aggregates() {
				panic(errUnbound)
			}
			old[b], taken[n] = n, true
		}
	}
	next := map[*bind]string{}
	for i, it := range c.items {
		if it.b == nil {
			continue
		}
		keep := it.e.op == "var" && it.e.b == it.b
		name := p.env[it.b]
		if !keep || taken[name] || (p.r != nil && p.r.IntN(2) == 0) {
			name = p.pick(taken)
		}
		next[it.b], taken[name] = name, true
		if cols[i] != name {
			cols[i] += " AS " + name
		}
	}
	// A pattern in ORDER BY or WHERE reads an old name as a reference.
	p.hidden = p.names()
	maps.Copy(old, next)
	p.env = old
	var b strings.Builder
	b.WriteString(kw + strings.Join(cols, ", "))
	// repeats panics when e is spelled as a column, and reads other variables.
	repeats := func(e *ex) {
		text := p.ex(e)
		for j, it := range c.items {
			if it.e.op != "var" && exprs[j] == text && !maps.Equal(refs(it.e), refs(e)) {
				panic(errAmbiguous)
			}
		}
	}
	if c.where != nil {
		repeats(c.where)
	}
	for i, k := range c.order {
		key := p.ex(k.e)
		repeats(k.e)
		b.WriteString([]string{" ORDER BY ", ", "}[min(i, 1)] + key)
		if k.desc {
			b.WriteString(" DESC")
		}
	}
	if c.skip >= 0 {
		fmt.Fprintf(&b, " SKIP %d", c.skip)
	}
	if c.limit >= 0 {
		fmt.Fprintf(&b, " LIMIT %d", c.limit)
	}
	b.WriteString(p.where(c.where))
	p.env, p.hidden = next, nil
	return b.String()
}

func (p *printer) props(ps []propEq) string {
	if len(ps) == 0 {
		return ""
	}
	parts := make([]string, len(ps))
	for i, q := range ps {
		parts[i] = q.key + ": " + p.ex(q.e)
	}
	return " {" + strings.Join(parts, ", ") + "}"
}

func (p *printer) pats(ps []*pathPat) string {
	out := make([]string, len(ps))
	for i, pt := range ps {
		var b strings.Builder
		if pt.b != nil {
			b.WriteString(p.env[pt.b] + " = ")
		}
		for j, n := range pt.nodes {
			if j > 0 {
				b.WriteString(p.rel(pt.rels[j-1]))
			}
			b.WriteString("(" + p.env[n.b])
			if n.label != "" {
				b.WriteString(":" + n.label)
			}
			b.WriteString(p.props(n.props) + ")")
		}
		out[i] = b.String()
	}
	return strings.Join(out, ", ")
}

func (p *printer) rel(r *relPat) string {
	in := p.env[r.b]
	if r.typ != "" {
		in += ":" + r.typ
	}
	if r.varlen {
		in += fmt.Sprintf("*%d..%d", r.lo, r.hi)
	}
	in = "-[" + in + p.props(r.props) + "]-"
	switch r.dir {
	case 1:
		return in + ">"
	case -1:
		return "<" + in
	}
	return in
}

func (p *printer) ex(e *ex) string {
	arg := func(i int) string { return p.ex(e.a[i]) }
	list := func() string {
		parts := make([]string, len(e.a))
		for i := range e.a {
			parts[i] = arg(i)
		}
		return strings.Join(parts, ", ")
	}
	switch e.op {
	case "var":
		if p.env[e.b] == "" {
			panic(errUnbound)
		}
		return p.env[e.b]
	case "lit":
		return e.s
	case "prop":
		return arg(0) + "." + e.s
	case "label":
		return "(" + arg(0) + ":" + e.s + ")"
	case "fn", "agg":
		if e.s == "count" && len(e.a) == 0 {
			return "count(*)"
		}
		return e.s + "(" + list() + ")"
	case "bin":
		return "(" + arg(0) + " " + e.s + " " + arg(1) + ")"
	case "not":
		return "(NOT " + arg(0) + ")"
	case "null":
		return "(" + arg(0) + " IS NULL)"
	case "notnull":
		return "(" + arg(0) + " IS NOT NULL)"
	case "list":
		return "[" + list() + "]"
	case "lc", "quant":
		src := p.ex(e.src)
		read := map[string]bool{}
		for b := range refs(e.pred, e.proj) {
			read[p.env[b]] = true
		}
		p.env[e.local] = p.pick(read)
		defer delete(p.env, e.local)
		body := p.env[e.local] + " IN " + src + p.where(e.pred)
		if e.op == "quant" {
			return e.s + "(" + body + ")"
		}
		if e.proj != nil {
			body += " | " + p.ex(e.proj)
		}
		return "[" + body + "]"
	case "pc":
		bs := p.introduce(e.pats)
		defer p.forget(bs)
		return "[" + p.pats(e.pats) + p.where(e.pred) + " | " + p.ex(e.proj) + "]"
	case "exists", "count":
		bs := p.introduce(e.pats)
		defer p.forget(bs)
		return strings.ToUpper(e.op) + " { MATCH " + p.pats(e.pats) + p.where(e.pred) + " }"
	}
	panic("cyphereq: expression " + e.op)
}
