package cyphereq_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// relGen draws statements whose result openCypher fixes: LIMIT only under an order
// over every column, no list whose order is the plan's, no expression that can
// fail.
type relGen struct {
	r     *rand.Rand
	scope []*bind
	// joins restricts the statements to those cheap over the joins graph.
	joins bool
}

// relGraph returns the statements that load a random small multigraph, with
// self-loops, parallel relationships, missing properties and integers equal to
// floats, or, for joins, 70 pairs, above the 64 rows a hash join needs.
func relGraph(r *rand.Rand, joins bool) []string {
	if joins {
		return []string{"UNWIND range(0, 69) AS i CREATE (:J {k: i, w: i % 5})-[:T {k: i, w: i % 7}]->(:K {k: i, w: i + 1})"}
	}
	props := func() string {
		var out []string
		if r.IntN(4) > 0 {
			out = append(out, fmt.Sprintf("k: %d", r.IntN(4)))
		}
		if r.IntN(3) > 0 {
			out = append(out, "w: "+testfw.Pick(r, []string{"0", "1", "1.0", "2", "2.5"}))
		}
		return "{" + strings.Join(out, ", ") + "}"
	}
	n := testfw.IntBetween(r, 3, 5)
	var parts []string
	for i := range n {
		parts = append(parts, fmt.Sprintf("(n%d:%s %s)", i, testfw.Pick(r, []string{"A", "B", "A:B"}), props()))
	}
	for range testfw.IntBetween(r, 3, 6) {
		parts = append(parts, fmt.Sprintf("(n%d)-[:%s %s]->(n%d)", r.IntN(n), testfw.Pick(r, []string{"R", "S"}), props(), r.IntN(n)))
	}
	out := []string{"CREATE " + strings.Join(parts, ", ")}
	if r.IntN(2) == 0 {
		out = append(out, "CREATE INDEX ink FOR (n:A) ON (n.k)", "CREATE INDEX irw FOR ()-[r:R]-() ON (r.w)")
	}
	return out
}

func (g *relGen) pct(n int) bool { return g.r.IntN(100) < n }

func (g *relGen) of(kinds ...bindKind) []*bind {
	var out []*bind
	for _, b := range g.scope {
		for _, k := range kinds {
			if b.kind == k {
				out = append(out, b)
			}
		}
	}
	return out
}

func (g *relGen) some(kinds ...bindKind) *bind {
	if bs := g.of(kinds...); len(bs) > 0 {
		return testfw.Pick(g.r, bs)
	}
	return nil
}

// within runs f with bs also visible.
func (g *relGen) within(bs []*bind, f func()) {
	old := g.scope
	g.scope = slices.Concat(old, bs)
	f()
	g.scope = old
}

func (g *relGen) statement() *stmt {
	s := &stmt{}
	add := func(c *clause) { s.clauses = append(s.clauses, c) }
	add(g.match(matchClause))
	most := 3
	if g.joins {
		add(g.match(matchClause))
		most = 1
	}
	for range g.r.IntN(most + 1) {
		switch x := g.r.IntN(10); {
		case x < 3 && !g.joins:
			add(g.match(matchClause))
		case x < 5 && !g.joins:
			add(g.match(optionalClause))
		case x < 6:
			add(g.unwind())
		default:
			add(g.project(withClause))
		}
	}
	add(g.project(returnClause))
	return s
}

func (g *relGen) unwind() *clause {
	c := &clause{kind: unwindClause, skip: -1, limit: -1}
	if ns := g.some(nodesBind); ns != nil {
		c.src, c.b = ref(ns), &bind{nodeBind}
	} else if b := g.some(nodeBind, relBind); b != nil && g.pct(50) {
		c.src, c.b = &ex{op: "list", a: []*ex{ref(b)}}, &bind{b.kind}
	} else {
		c.src, c.b = &ex{op: "list", a: []*ex{g.value(1), g.value(1)}}, &bind{valueBind}
	}
	g.scope = append(g.scope, c.b)
	return c
}

func (g *relGen) label() string {
	if g.joins {
		return testfw.Pick(g.r, []string{"J", "K"})
	}
	return testfw.Pick(g.r, []string{"", "", "", "A", "B"})
}

// path draws a path pattern; its new variables are appended to *fresh and only
// become visible to its property maps, which the caller fills. used holds the bound
// relationships of the clause: openCypher refuses to name one twice in a MATCH.
func (g *relGen) path(hops, named int, fresh *[]*bind, used map[*bind]bool) *pathPat {
	p := &pathPat{}
	node := func() *nodePat {
		if b := g.some(nodeBind); b != nil && g.pct(35) {
			return &nodePat{b: b, bound: true}
		}
		n := &nodePat{label: g.label()}
		if g.pct(named) {
			n.b = &bind{nodeBind}
			*fresh = append(*fresh, n.b)
		} else if same := *fresh; len(same) > 0 && same[0].kind == nodeBind && g.pct(20) {
			return &nodePat{b: same[0]}
		}
		return n
	}
	p.nodes = append(p.nodes, node())
	for range hops {
		r := &relPat{dir: g.r.IntN(3) - 1}
		if g.joins {
			r.typ = "T"
		} else if g.pct(40) {
			r.typ = testfw.Pick(g.r, []string{"R", "S"})
		}
		b := g.some(relBind)
		switch {
		case b != nil && !used[b] && g.pct(35):
			r.b, r.bound, r.typ = b, true, ""
			used[b] = true
		case !g.joins && g.pct(25):
			r.varlen, r.lo = true, g.r.IntN(2)
			r.hi = r.lo + g.r.IntN(2)
			if r.hi == 0 {
				r.hi = 1
			}
			if g.pct(30) {
				r.b = &bind{relsBind}
				*fresh = append(*fresh, r.b)
			}
		case g.pct(named):
			r.b = &bind{relBind}
			*fresh = append(*fresh, r.b)
		}
		p.rels, p.nodes = append(p.rels, r), append(p.nodes, node())
	}
	return p
}

// fill gives elements of pats property maps, which may read any variable visible
// in the pattern.
func (g *relGen) fill(pats []*pathPat) {
	key := func() []propEq { return []propEq{{testfw.Pick(g.r, []string{"k", "w"}), g.value(1)}} }
	for _, p := range pats {
		for _, n := range p.nodes {
			if g.pct(12) {
				n.props = key()
			}
		}
		for _, r := range p.rels {
			if g.pct(10) {
				r.props = key()
			}
		}
	}
}

func (g *relGen) match(kind clauseKind) *clause {
	c := &clause{kind: kind, skip: -1, limit: -1}
	var fresh []*bind
	used := map[*bind]bool{}
	n := 1
	if !g.joins && g.pct(30) {
		n = 2
	}
	for range n {
		p := g.path(g.r.IntN(3), 70, &fresh, used)
		if g.pct(25) && len(p.rels) > 0 {
			p.b = &bind{pathBind}
			fresh = append(fresh, p.b)
		}
		c.pats = append(c.pats, p)
	}
	visible := len(g.scope)
	g.scope = append(g.scope, fresh...)
	// A property map cannot read the path or the list of relationships being
	// matched.
	all := g.scope
	g.scope = nil
	for i, b := range all {
		if i < visible || b.kind == nodeBind || b.kind == relBind {
			g.scope = append(g.scope, b)
		}
	}
	g.fill(c.pats)
	g.scope = all
	if g.pct(45) || g.joins {
		c.where = g.pred(2)
		if vs := g.of(nodeBind, relBind); g.joins && len(vs) > 1 {
			testfw.Shuffle(g.r, vs)
			key := func() string { return testfw.Pick(g.r, []string{"k", "w"}) }
			c.where = binary(prop(vs[0], key()), "=", prop(vs[1], key()))
		}
	}
	return c
}

// ─── projections ────────────────────────────────────────────────────────────

func (g *relGen) project(kind clauseKind) *clause {
	c := &clause{kind: kind, skip: -1, limit: -1}
	var next []*bind
	add := func(e *ex, b *bind) {
		c.items = append(c.items, &item{e: e, b: b})
		if b != nil {
			next = append(next, b)
		}
	}
	agg := g.pct(25)
	c.distinct = !agg && g.pct(15)
	carried := map[*bind]bool{}
	for range testfw.IntBetween(g.r, 1, 3) {
		b := g.some(nodeBind, relBind, valueBind, boolBind, pathBind)
		switch {
		case b != nil && b.kind == pathBind && kind == returnClause:
			c.items = append(c.items, &item{e: pathValue(b), path: true})
		case b != nil && !carried[b] && g.pct(60):
			carried[b] = true
			if g.pct(60) {
				add(ref(b), b)
			} else {
				add(ref(b), &bind{b.kind})
			}
		case g.pct(25):
			add(g.pred(1), &bind{boolBind})
		default:
			add(g.value(2), &bind{valueBind})
		}
	}
	if agg {
		for range testfw.IntBetween(g.r, 1, 2) {
			switch b := g.some(nodeBind); {
			case b != nil && kind == withClause && g.pct(40):
				add(aggregate("collect", ref(b)), &bind{nodesBind})
			case g.pct(50):
				add(aggregate("count"), &bind{valueBind})
			default:
				add(aggregate(testfw.Pick(g.r, []string{"count", "min", "max", "sum"}), g.value(1)), &bind{valueBind})
			}
		}
	}
	// ORDER BY and WHERE read the new variables and, when each row comes from one
	// row, the old ones. Behind a LIMIT the WHERE reads the new ones only: among
	// rows equal in every column the plan chooses, and they may differ in an old one.
	old := g.scope
	g.scope = next
	if agg || c.distinct {
		old = nil
	}
	g.within(old, func() { g.order(c) })
	if c.limit >= 0 {
		old = nil
	}
	if c.kind == withClause && g.pct(40) {
		g.within(old, func() { c.where = g.pred(2) })
	}
	return c
}

func (g *relGen) order(c *clause) {
	if g.pct(35) {
		if g.pct(50) {
			c.order = append(c.order, sortKey{g.value(1), g.pct(50)})
		}
		total := true
		for _, it := range c.items {
			switch {
			case it.b == nil || it.b.kind == nodesBind || it.b.kind == pathBind || it.b.kind == relsBind:
				total = false
			case it.b.kind == valueBind || it.b.kind == boolBind:
				c.order = append(c.order, sortKey{kept(ref(it.b)), g.pct(30)})
			default:
				c.order = append(c.order, sortKey{kept(call("id", ref(it.b))), g.pct(30)})
			}
		}
		if total && g.pct(70) {
			c.limit = testfw.IntBetween(g.r, 1, 4)
			if g.pct(30) {
				c.skip = g.r.IntN(2)
			}
		}
	}
}

// pathValue returns the parts of a path a check needs: its length, the ids of its
// nodes, and the id and ends of each relationship.
func pathValue(p *bind) *ex {
	n, r := &bind{nodeBind}, &bind{relBind}
	return kept(&ex{op: "list", a: []*ex{
		call("length", ref(p)),
		{op: "lc", local: n, src: call("nodes", ref(p)), proj: call("id", ref(n))},
		{op: "lc", local: r, src: call("relationships", ref(p)), proj: &ex{op: "list", a: []*ex{
			call("id", ref(r)), call("id", call("startNode", ref(r))), call("id", call("endNode", ref(r))),
		}}},
	}})
}

// ─── expressions ────────────────────────────────────────────────────────────

// value returns an expression that gives an integer, a float or null.
func (g *relGen) value(d int) *ex {
	if b := g.some(valueBind); b != nil && g.pct(35) {
		return ref(b)
	}
	switch x := g.r.IntN(12); {
	case x < 5:
		if b := g.some(nodeBind, relBind); b != nil {
			return prop(b, testfw.Pick(g.r, []string{"k", "w"}))
		}
	case x < 6:
		if b := g.some(nodeBind, relBind); b != nil {
			return call("id", ref(b))
		}
	case x < 7:
		if b := g.some(pathBind); b != nil {
			return call("length", ref(b))
		}
		if b := g.some(relsBind, nodesBind); b != nil {
			return call("size", ref(b))
		}
	case x < 8 && d > 0:
		return binary(g.value(d-1), testfw.Pick(g.r, []string{"+", "*"}), num(g.r.IntN(3)))
	case x < 9 && d > 0:
		return g.sub("count")
	case x < 11 && d > 0:
		return call("size", g.list(d-1))
	}
	return num(g.r.IntN(4))
}

// list returns a list whose size and elements' multiplicity are fixed.
func (g *relGen) list(d int) *ex {
	if g.pct(50) {
		local := &bind{valueBind}
		e := &ex{op: "lc", local: local, src: &ex{op: "list", a: []*ex{num(0), g.value(0), g.value(0)}}}
		g.within([]*bind{local}, func() {
			e.pred = g.pred(d)
			if g.pct(50) {
				e.proj = g.value(d)
			}
		})
		return e
	}
	return g.sub("pc")
}

// sub returns a pattern comprehension or a subquery over one path.
func (g *relGen) sub(op string) *ex {
	var fresh []*bind
	p := g.path(1, 60, &fresh, map[*bind]bool{})
	e := &ex{op: op, pats: []*pathPat{p}}
	g.within(fresh, func() {
		g.fill(e.pats)
		if g.pct(40) {
			e.pred = g.pred(0)
		}
		if op == "pc" {
			e.proj = g.value(0)
		}
	})
	return e
}

func (g *relGen) pred(d int) *ex {
	if b := g.some(boolBind); b != nil && g.pct(20) {
		return ref(b)
	}
	switch x := g.r.IntN(13); {
	case x < 3:
		if b := g.some(nodeBind, relBind); b != nil {
			return unary(testfw.Pick(g.r, []string{"null", "notnull"}), prop(b, testfw.Pick(g.r, []string{"k", "w"})))
		}
	case x < 5:
		if bs := g.of(nodeBind); len(bs) > 1 {
			testfw.Shuffle(g.r, bs)
			return binary(ref(bs[0]), testfw.Pick(g.r, []string{"=", "<>"}), ref(bs[1]))
		}
	case x < 7 && d > 0:
		return binary(g.pred(d-1), testfw.Pick(g.r, []string{"AND", "OR"}), g.pred(d-1))
	case x < 8 && d > 0:
		return unary("not", g.pred(d-1))
	case x < 9 && d > 0:
		return g.sub("exists")
	case x < 10 && d > 0:
		local := &bind{valueBind}
		e := &ex{op: "quant", s: testfw.Pick(g.r, []string{"any", "all", "none"}), local: local, src: &ex{op: "list", a: []*ex{num(1), g.value(0)}}}
		g.within([]*bind{local}, func() { e.pred = g.pred(d - 1) })
		return e
	case x < 11 && !g.joins:
		if b := g.some(nodeBind); b != nil {
			return &ex{op: "label", s: testfw.Pick(g.r, []string{"A", "B"}), a: []*ex{ref(b)}}
		}
	}
	return binary(g.value(d), testfw.Pick(g.r, []string{"=", "<>", "<", ">", ">="}), g.value(0))
}
