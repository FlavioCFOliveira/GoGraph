package cypherduel_test

import (
	"fmt"
	"slices"
	"strings"
)

var (
	labels = []string{"A", "B", "C"}
	types  = []string{"R", "S"}
)

type nodePattern struct {
	v      string
	labels []string
	key    string
	val    *expression
}

type relPattern struct {
	v      string
	types  []string
	dir    byte // '>', '<' or '-'
	lo, hi int
	key    string
	val    *expression
}

type pattern struct {
	s     string
	v     string // the name of the path
	nodes []*nodePattern
	rels  []*relPattern
}

type patternOptions struct {
	start  *symbol // the bound node the path begins at
	hops   int
	name   bool
	closed bool            // names nothing new
	bare   bool            // a node without a label or a property
	used   map[string]bool // the relationships that the clause names already
}

func (g *gen) propertyMap(sc scope, node bool) (k string, val *expression, text string) {
	kind := pick[byte](g, kInt, kInt, kInt, kString, kDate)
	e := g.scalar(kind, sc, 0)
	k = pick(g, keysOf(kind, node)...)
	return k, &e, " {" + k + ": " + e.s + "}"
}

// pattern draws a path. Its property maps read outer; its names come from sc or are new.
func (g *gen) pattern(outer, sc scope, o patternOptions) (*pattern, scope) {
	sc = slices.Clone(sc)
	if o.used == nil {
		o.used = map[string]bool{}
	}
	pp := &pattern{}
	node := func(first bool) string {
		n, bound := &nodePattern{}, false
		if first && o.start != nil {
			n.v, bound = o.start.name, true
		} else if xs := sc.of("n", true); len(xs) > 0 && g.chance(20) && (!g.wide || !first) {
			n.v, bound = pick(g, xs...).name, true
		} else if !o.closed && g.chance(80) {
			n.v = g.name("n")
			sc = append(sc, symbol{name: n.v, k: kNode})
		}
		s := n.v
		if o.bare {
			pp.nodes = append(pp.nodes, n)
			return "(" + s + ")"
		}
		if g.chance(25) && (!bound || g.chance(30)) {
			n.labels = append(n.labels, pick(g, labels...))
			if g.chance(15) {
				n.labels = append(n.labels, pick(g, labels...))
			}
			s += ":" + strings.Join(n.labels, ":")
		}
		if g.chance(10) {
			var text string
			n.key, n.val, text = g.propertyMap(outer, true)
			s += text
		}
		pp.nodes = append(pp.nodes, n)
		return "(" + s + ")"
	}
	s := node(true)
	for range o.hops {
		r, text := g.relationship(outer, &sc, o)
		pp.rels = append(pp.rels, r)
		s += text + node(false)
	}
	if o.name {
		pp.v = g.name("p")
		s = pp.v + " = " + s
		sc = append(sc, symbol{name: pp.v, k: kPath})
	}
	pp.s = s
	return pp, sc
}

func (g *gen) relationship(outer scope, sc *scope, o patternOptions) (*relPattern, string) {
	r := &relPattern{dir: pick[byte](g, '>', '>', '<', '-'), lo: 1, hi: 1}
	long := false
	if xs := sc.of("r", true); len(xs) > 0 && g.chance(25) {
		if v := pick(g, xs...).name; !o.used[v] { // twice in one clause is refused
			r.v = v
		}
	} else if g.chance(20) {
		long, r.lo, r.hi = true, g.draw(2), 1+g.draw(3)
	} else if !o.closed && g.chance(60) {
		r.v = g.name("r")
		*sc = append(*sc, symbol{name: r.v, k: kRel})
	}
	if r.v != "" {
		o.used[r.v] = true
	}
	in := r.v
	if g.chance(35) {
		r.types = []string{pick(g, types...)}
		if g.chance(15) {
			r.types = types
		}
		in += ":" + strings.Join(r.types, "|")
	}
	if long {
		in += fmt.Sprintf("*%d..%d", r.lo, r.hi)
	}
	if g.chance(7) {
		var text string
		r.key, r.val, text = g.propertyMap(outer, false)
		in += text
	}
	return r, arrow(r.dir, in)
}

func arrow(dir byte, in string) string {
	switch dir {
	case '>':
		return "-[" + in + "]->"
	case '<':
		return "<-[" + in + "]-"
	}
	return "-[" + in + "]-"
}

// matcher joins patterns for one row; no relationship is used twice.
type matcher struct {
	t     *run
	outer row
	ps    []*pattern
	where *expression
	used  map[*rel]bool
	ns    []*node // the path that is walked
	rs    []*rel
	out   []row
}

// match returns the rows of the patterns ps for the row w that satisfy where.
func match(t *run, w row, ps []*pattern, where *expression) []row {
	m := &matcher{t: t, outer: w, ps: ps, where: where, used: map[*rel]bool{}}
	m.path(0, w)
	return m.out
}

func (m *matcher) holds(v any, k string, val *expression) bool {
	if val == nil {
		return true
	}
	x := val.f(m.t, m.outer)
	return x != nil && property(v, k) == x
}

func (m *matcher) path(i int, w row) {
	if i == len(m.ps) {
		if m.where == nil || m.where.f(m.t, w) == true {
			if m.out = append(m.out, w); len(m.out) > maxRows {
				drop("too many rows")
			}
		}
		return
	}
	begin := func(n *node) {
		ns, rs := m.ns, m.rs
		m.ns, m.rs = []*node{n}, nil
		m.at(i, 0, w)
		m.ns, m.rs = ns, rs
	}
	if v, bound := w[m.ps[i].nodes[0].v]; bound {
		if n, ok := v.(*node); ok {
			begin(n)
		}
		return
	}
	for _, n := range m.t.g.ns {
		begin(n)
	}
}

// at tests the node pattern j of path i against the last node of the walk.
func (m *matcher) at(i, j int, w row) {
	m.t.step()
	n, np := m.ns[len(m.ns)-1], m.ps[i].nodes[j]
	if n.gone {
		return
	}
	if np.v != "" {
		if b, bound := w[np.v]; !bound {
			w = with(w, np.v, n)
		} else if b != any(n) {
			return
		}
	}
	for _, l := range np.labels {
		if !n.labels[l] {
			return
		}
	}
	if !m.holds(n, np.key, np.val) {
		return
	}
	if j < len(m.ps[i].rels) {
		m.hop(i, j, 0, w)
		return
	}
	if v := m.ps[i].v; v != "" {
		w = with(w, v, path{slices.Clone(m.ns), slices.Clone(m.rs)})
	}
	m.path(i+1, w)
}

// hop walks the relationship pattern j of path i, of which depth relationships are walked.
func (m *matcher) hop(i, j, depth int, w row) {
	rp := m.ps[i].rels[j]
	if depth >= rp.lo {
		m.at(i, j+1, w)
	}
	if depth == rp.hi {
		return
	}
	bound, isBound := w[rp.v]
	from := m.ns[len(m.ns)-1]
	for _, r := range m.t.g.rs {
		if r.gone || m.used[r] || rp.v != "" && isBound && bound != any(r) {
			continue
		}
		var to *node
		switch {
		case rp.dir != '<' && r.a == from:
			to = r.b
		case rp.dir != '>' && r.b == from:
			to = r.a
		default:
			continue
		}
		if len(rp.types) > 0 && !slices.Contains(rp.types, r.typ) || !m.holds(r, rp.key, rp.val) {
			continue
		}
		next := w
		if rp.v != "" {
			next = with(w, rp.v, r)
		}
		m.used[r] = true
		m.ns, m.rs = append(m.ns, to), append(m.rs, r)
		m.hop(i, j, depth+1, next)
		m.ns, m.rs = m.ns[:len(m.ns)-1], m.rs[:len(m.rs)-1]
		delete(m.used, r)
	}
}

// shortest draws a MATCH of shortestPath or allShortestPaths between two bound nodes. The
// reference lists the trails of one length after the other and stops at the first length
// that satisfies the condition. Which of several shortest paths shortestPath returns is
// open, so only its length is used.
func (g *gen) shortest(sc scope, optional bool) (clause, scope) {
	ns := sc.of("n", true)
	a, b := g.choose(ns), pick(g, ns...)
	fn, k := "allShortestPaths", byte(kPath)
	if g.chance(50) {
		fn, k = "shortestPath", kShortest
	}
	rp := &relPattern{dir: pick[byte](g, '>', '<', '-'), lo: g.draw(2)}
	hi, bound := g.draw(5), ""
	if hi > 0 {
		bound = fmt.Sprint(hi)
	}
	if g.chance(30) {
		rp.types = []string{pick(g, types...)}
	}
	in := ""
	if len(rp.types) > 0 {
		in = ":" + rp.types[0]
	}
	in += fmt.Sprintf("*%d..%s", rp.lo, bound)
	p := symbol{name: g.name("p"), k: k}
	pp := &pattern{v: p.name, nodes: []*nodePattern{{v: a.name}, {v: b.name}}, rels: []*relPattern{rp}}
	s := fmt.Sprintf("MATCH %s = %s((%s)%s(%s))", p.name, fn, a.name, arrow(rp.dir, in), b.name)
	if optional {
		s = "OPTIONAL " + s
	}
	var where *expression
	if g.chance(60) {
		q := g.pathCondition(sc, p.name)
		where = &q
		s += " WHERE " + q.s
	}
	return clause{s, func(t *run, ws []row) []row {
		var out []row
		for _, w := range ws {
			var ms []row
			last := len(t.g.rs)
			if hi > 0 {
				last = min(last, hi)
			}
			for l := rp.lo; l <= last && len(ms) == 0; l++ {
				one := *rp
				one.lo, one.hi = l, l
				q := *pp
				q.rels = []*relPattern{&one}
				ms = match(t, w, []*pattern{&q}, where)
			}
			if fn == "shortestPath" && len(ms) > 1 {
				ms = ms[:1]
			}
			if len(ms) == 0 && optional {
				ms = []row{with(w, p.name, nil)}
			}
			out = append(out, ms...)
		}
		return out
	}}, sc.with(p)
}

// pathCondition draws a condition on the elements of the path p, or on the whole of it.
func (g *gen) pathCondition(sc scope, p string) expression {
	z, fn := g.name("z"), pick(g, "nodes", "relationships")
	k, op := pick(g, "v", "w", "i"), pick(g, ">", "<>", "<")
	limit := g.integer(sc, 0)
	quantifier := pick(g, "all", "all", "none", "any")
	q := expression{s: fmt.Sprintf("%s(%s IN %s(%s) WHERE %s.%s %s %s)", quantifier, z, fn, p, z, k, op, limit.s), k: kBool, f: func(t *run, w row) any {
		x, _ := w[p].(path)
		var es []any
		for _, n := range x.ns {
			if fn == "nodes" {
				es = append(es, n)
			}
		}
		for _, r := range x.rs {
			if fn != "nodes" {
				es = append(es, r)
			}
		}
		c := limit.f(t, w)
		var r any = quantifier == "all"
		for _, e := range es {
			var holds any
			if v := property(e, k); v != nil && c != nil {
				switch d := compare(v, c); op {
				case ">":
					holds = d > 0
				case "<":
					holds = d < 0
				default:
					holds = d != 0
				}
			}
			r = and(r, holds, quantifier == "all")
		}
		if quantifier == "none" {
			return not(r)
		}
		return r
	}}
	if !g.chance(25) {
		return q
	}
	n := g.draw(3)
	return expression{s: fmt.Sprintf("(%s AND length(%s) > %d)", q.s, p, n), k: kBool, f: func(t *run, w row) any {
		x, _ := w[p].(path)
		return and(q.f(t, w), len(x.rs) > n, true)
	}}
}
