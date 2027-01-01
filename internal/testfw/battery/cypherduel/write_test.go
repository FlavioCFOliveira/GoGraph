package cypherduel_test

import (
	"fmt"
	"slices"
	"strings"
)

// The writing clauses. A value that holds a pattern or a subquery is computed for every row
// before the clause writes; any other value, those of a MERGE and those in the body of a
// FOREACH or a CALL row by row (docs/cypher.md, "Values that read the graph").

// values returns the value j of row i, as the clause sees it.
func values(t *run, ws []row, es []expression) func(i, j int) any {
	before := make([][]any, len(ws))
	for i, w := range ws {
		before[i] = make([]any, len(es))
		for j, e := range es {
			if e.reads {
				before[i][j] = e.f(t, w)
			}
		}
	}
	return func(i, j int) any {
		if es[j].reads {
			return before[i][j]
		}
		return es[j].f(t, ws[i])
	}
}

// written draws a property that a clause writes, and its value.
func (g *gen) written(sc scope, d int, node bool) (string, expression) {
	k := pick[byte](g, kInt, kInt, kInt, kInt, kString, kDate, kList)
	if k == kList {
		return "l", g.plainList()
	}
	keys := slices.DeleteFunc(keysOf(k, node), func(s string) bool { return s == "i" })
	return pick(g, keys...), g.scalar(k, sc, d)
}

// setItem is one item of a SET or a REMOVE: of a label when it is not empty.
type setItem struct {
	x, key, label string
	remove        bool
}

func (g *gen) set(sc scope, d int) (clause, bool) {
	xs := sc.of("nr", true)
	if len(xs) == 0 {
		return clause{}, false
	}
	var its []setItem
	var es []expression
	var ss []string
	word := "SET "
	if g.chance(12) {
		word = "REMOVE "
	}
	for range 1 + g.draw(2) {
		x := g.choose(xs)
		it := setItem{x: x.name, remove: word == "REMOVE "}
		var e expression
		it.key, e = g.written(sc, d, x.k == kNode)
		c := g.draw(10)
		switch {
		case x.k == kNode && c >= 8:
			it.label, e = pick(g, labels...), constant(kInt, nil)
			ss = append(ss, it.x+":"+it.label)
		case it.remove:
			e = constant(kInt, nil)
			ss = append(ss, it.x+"."+it.key)
		case c >= 6:
			ss = append(ss, it.x+" += {"+it.key+": "+e.s+"}")
		default:
			ss = append(ss, it.x+"."+it.key+" = "+e.s)
		}
		its, es = append(its, it), append(es, e)
	}
	return clause{word + strings.Join(ss, ", "), func(t *run, ws []row) []row {
		value := values(t, ws, es)
		for i, w := range ws {
			for j, it := range its {
				if it.label == "" {
					t.g.set(w[it.x], it.key, value(i, j))
				} else if n, ok := w[it.x].(*node); ok && !n.gone {
					delete(n.labels, it.label)
					if !it.remove {
						n.labels[it.label] = true
						t.g.checkUnique(n)
					}
				}
			}
		}
		return ws
	}}, true
}

// alive returns the node that w holds in x, and drops a statement that creates at a null or a deleted one.
func alive(w row, x string) *node {
	n, _ := w[x].(*node)
	if n == nil || n.gone {
		drop("a relationship at a null or deleted node")
	}
	return n
}

func (g *gen) create(sc scope, d int) (clause, scope) {
	k1, e1 := g.written(sc, d, false)
	k2, e2 := g.written(sc, d, true)
	l, typ := pick(g, labels...), pick(g, types...)
	n, r := symbol{name: g.name("n"), k: kNode}, symbol{name: g.name("r"), k: kRel}
	ns := sc.of("n", false)
	c := g.draw(10)
	switch {
	case len(ns) > 1 && c >= 7:
		x, y := g.choose(ns), pick(g, ns...)
		return clause{fmt.Sprintf("CREATE (%s)-[%s:%s {%s: %s}]->(%s)", x.name, r.name, typ, k1, e1.s, y.name), func(t *run, ws []row) []row {
			value := values(t, ws, []expression{e1})
			out := make([]row, len(ws))
			for i, w := range ws {
				a, b := alive(w, x.name), alive(w, y.name)
				out[i] = with(w, r.name, t.g.addRel(a, typ, b, map[string]any{k1: value(i, 0)}))
			}
			return out
		}}, sc.with(r)
	case len(ns) > 0 && c >= 3:
		x := g.choose(ns)
		return clause{fmt.Sprintf("CREATE (%s)<-[%s:%s {%s: %s}]-(%s:%s {%s: %s})", x.name, r.name, typ, k1, e1.s, n.name, l, k2, e2.s), func(t *run, ws []row) []row {
			value := values(t, ws, []expression{e1, e2})
			out := make([]row, len(ws))
			for i, w := range ws {
				a := alive(w, x.name)
				v1, v2 := value(i, 0), value(i, 1)
				b := t.g.addNode([]string{l}, map[string]any{k2: v2})
				out[i] = with(with(w, n.name, b), r.name, t.g.addRel(b, typ, a, map[string]any{k1: v1}))
			}
			return out
		}}, sc.with(n, r)
	}
	return clause{fmt.Sprintf("CREATE (%s:%s {%s: %s})", n.name, l, k2, e2.s), func(t *run, ws []row) []row {
		value := values(t, ws, []expression{e2})
		out := make([]row, len(ws))
		for i, w := range ws {
			out[i] = with(w, n.name, t.g.addNode([]string{l}, map[string]any{k2: value(i, 0)}))
		}
		return out
	}}, sc.with(n)
}

// merge draws a MERGE of a node, of a relationship between two bound nodes, or of a
// relationship to a new node. Each row finds what the one before created.
func (g *gen) merge(sc scope, d int) (clause, scope) {
	kc, ec := g.written(sc, d, false)
	km, em := g.written(sc, d, false)
	k, e := "v", g.integer(sc, d)
	if g.chance(40) {
		k = uniqueKey
	}
	if e.s == "null" { // refused before the statement runs
		e = constant(kInt, int64(1))
	}
	l, typ, dir := pick(g, labels...), pick(g, types...), pick(g, "->", "-")
	n, r := symbol{name: g.name("n"), k: kNode}, symbol{name: g.name("r"), k: kRel}
	ns := sc.of("n", false)
	var s string
	var bound scope
	target := n
	var find func(t *run, w row) []row
	var make1 func(t *run, w row) row
	between := func(z *rel, a, b *node) bool {
		return z.a == a && z.b == b || dir == "-" && z.a == b && z.b == a
	}
	value := func(t *run, w row) any {
		v := e.f(t, w)
		if v == nil {
			drop("a MERGE on null")
		}
		return v
	}
	c := g.draw(10)
	switch {
	case len(ns) > 1 && c >= 6:
		x, y := g.choose(ns), pick(g, ns...)
		target, bound = r, scope{r}
		s = fmt.Sprintf("(%s)-[%s:%s]%s(%s)", x.name, r.name, typ, dir, y.name)
		find = func(t *run, w row) (hits []row) {
			a, b := alive(w, x.name), alive(w, y.name)
			for _, z := range t.g.rs {
				if !z.gone && z.typ == typ && between(z, a, b) {
					hits = append(hits, with(w, r.name, z))
				}
			}
			return hits
		}
		make1 = func(t *run, w row) row {
			return with(w, r.name, t.g.addRel(alive(w, x.name), typ, alive(w, y.name), nil))
		}
	case len(ns) > 0 && c >= 3:
		x := g.choose(ns)
		bound = scope{n, r}
		s = fmt.Sprintf("(%s)-[%s:%s]%s(%s:%s {%s: %s})", x.name, r.name, typ, dir, n.name, l, k, e.s)
		find = func(t *run, w row) (hits []row) {
			a, v := alive(w, x.name), value(t, w)
			for _, z := range t.g.rs {
				for _, b := range distinctEnds(z) {
					if !z.gone && z.typ == typ && between(z, a, b) && b.labels[l] && b.props[k] == v {
						hits = append(hits, with(with(w, r.name, z), n.name, b))
					}
				}
			}
			return hits
		}
		make1 = func(t *run, w row) row {
			b := t.g.addNode([]string{l}, map[string]any{k: value(t, w)})
			return with(with(w, n.name, b), r.name, t.g.addRel(alive(w, x.name), typ, b, nil))
		}
	default:
		bound = scope{n}
		s = fmt.Sprintf("(%s:%s {%s: %s})", n.name, l, k, e.s)
		find = func(t *run, w row) (hits []row) {
			v := value(t, w)
			for _, b := range t.g.ns {
				if !b.gone && b.labels[l] && b.props[k] == v {
					hits = append(hits, with(w, n.name, b))
				}
			}
			return hits
		}
		make1 = func(t *run, w row) row {
			return with(w, n.name, t.g.addNode([]string{l}, map[string]any{k: value(t, w)}))
		}
	}
	s = fmt.Sprintf("MERGE %s ON CREATE SET %s.%s = %s ON MATCH SET %s.%s = %s", s, target.name, kc, ec.s, target.name, km, em.s)
	return clause{s, func(t *run, ws []row) []row {
		var out []row
		for _, w := range ws {
			hits := find(t, w)
			reorder(t, hits) // ON MATCH writes them one by one, and can read what it wrote
			if len(hits) == 0 {
				h := make1(t, w)
				t.g.set(h[target.name], kc, ec.f(t, w))
				hits = []row{h}
			} else {
				for _, h := range hits {
					t.g.set(h[target.name], km, em.f(t, w))
				}
			}
			out = append(out, hits...)
		}
		return out
	}}, sc.with(bound...)
}

func distinctEnds(z *rel) []*node {
	if z.a == z.b {
		return []*node{z.a}
	}
	return []*node{z.a, z.b}
}

// remove draws one or two DELETE clauses of variables, which run together: the first may
// leave relationships that the second removes.
func (g *gen) remove(sc scope) (clause, scope, bool) {
	xs := sc.of("nr", true)
	if len(xs) == 0 {
		return clause{}, sc, false
	}
	type target struct {
		x      string
		detach bool
	}
	var ts []target
	var ss []string
	nodes := false
	for range 1 + g.draw(4)/3 {
		x := g.choose(xs)
		one := target{x.name, x.k == kNode && !g.chance(15)}
		s := "DELETE " + x.name
		if one.detach {
			s = "DETACH " + s
		}
		nodes = nodes || x.k == kNode
		ts, ss = append(ts, one), append(ss, s)
	}
	out := slices.Clone(sc)
	for i := range out {
		out[i].gone = out[i].gone || out[i].k == kRel || strings.IndexByte("pqN", out[i].k) >= 0 || nodes && out[i].k == kNode
	}
	return clause{strings.Join(ss, " "), func(t *run, ws []row) []row {
		for _, w := range ws {
			for _, one := range ts {
				switch x := w[one.x].(type) {
				case *rel:
					x.gone = true
				case *node:
					x.gone = true
					for _, r := range t.g.rs {
						r.gone = r.gone || one.detach && (r.a == x || r.b == x)
					}
				}
			}
		}
		for _, r := range t.g.rs {
			if !r.gone && (r.a.gone || r.b.gone) {
				drop("a DELETE of a node with relationships")
			}
		}
		return ws
	}}, out, true
}

func (g *gen) foreach(sc scope, d int) clause {
	l, z := g.list(sc, d), symbol{name: g.name("z"), k: kInt}
	if xs := sc.of("N", false); len(xs) > 0 && g.chance(60) {
		l, z = variable(g.choose(xs)), symbol{name: g.name("z"), k: kNode}
	}
	in := sc.with(z)
	body, _ := g.create(in, d)
	if s, ok := g.set(in, d); ok && g.chance(60) {
		if g.chance(70) {
			body = s
		} else {
			body = sequence(s, body)
		}
	}
	return clause{"FOREACH (" + z.name + " IN " + l.s + " | " + body.s + ")", func(t *run, ws []row) []row {
		value := values(t, ws, []expression{l})
		for i, w := range ws {
			es, _ := elements(value(i, 0))
			for _, e := range es {
				body.run(t, []row{with(w, z.name, e)})
			}
		}
		return ws
	}}
}

// callWrite draws a CALL that writes and returns nothing: it runs for one row after the other.
func (g *gen) callWrite(sc scope, d int) clause {
	b, ok := g.set(sc, d)
	if c, _, some := g.remove(sc); some && g.chance(30) {
		b, ok = c, true
	}
	if !ok {
		b, _ = g.create(sc, d)
	}
	s := b.s
	if len(sc) > 0 {
		s = "WITH " + strings.Join(namesOf(sc), ", ") + " " + s
	}
	return clause{"CALL { " + s + " }", func(t *run, ws []row) []row {
		for _, w := range ws {
			b.run(t, []row{w})
		}
		return ws
	}}
}

// writing draws one writing clause.
func (g *gen) writing(sc scope, d int) (clause, scope) {
	c := g.draw(22)
	if g.deletes && g.chance(50) {
		c = 21
	}
	if c < 6 {
		if s, ok := g.set(sc, d); ok {
			return s, sc
		}
	}
	switch {
	case c < 9:
		return g.create(sc, d)
	case c < 12:
		return g.merge(sc, d)
	case c < 14:
		return g.foreach(sc, d), sc
	case c < 16:
		s := g.callWrite(sc, d)
		out := slices.Clone(sc)
		if strings.Contains(s.s, "DELETE") {
			for i := range out {
				out[i].gone = out[i].gone || strings.IndexByte("nrpqN", out[i].k) >= 0
			}
		}
		return s, out
	}
	if s, out, ok := g.remove(sc); ok {
		return s, out
	}
	return g.create(sc, d)
}

// statement is a drawn statement and its meaning.
type statement struct {
	s     string
	cols  scope
	run   func(*run) []row
	total bool // the rows have one defined order
	write bool
}

func start(f func(*run, []row) []row) func(*run) []row {
	return func(t *run) []row { return f(t, []row{{}}) }
}

// statement draws a statement; in wide mode one that reads.
func (g *gen) statement() statement {
	d := g.draw(3)
	if g.wide {
		d = min(d, 1)
		if g.bulk || g.chance(50) {
			return g.overScan(d)
		}
	}
	write := !g.wide && g.chance(50)
	if !write && g.chance(12) {
		return g.union(d)
	}
	if !g.wide && g.chance(12) {
		return g.overForms(d, write)
	}
	c, sc := g.match(nil, d, g.chance(10))
	cs := []clause{c}
	n := g.draw(3)
	if write {
		n = 1 + g.draw(4)
		g.deletes = g.chance(35)
	}
	for i := range n {
		if write && (i == 0 || g.chance(55)) {
			c, sc = g.writing(sc, d)
			cs = append(cs, c)
			if g.chance(40) {
				c, sc, _ = g.project("WITH", sc, d, nil, 0)
			} else {
				c = g.carry(sc)
			}
			cs = append(cs, c)
			continue
		}
		c, sc = g.reading(sc, d)
		cs = append(cs, c)
	}
	s := g.finish(cs, sc, d)
	s.write = write
	return s
}

// finish adds the RETURN.
func (g *gen) finish(cs []clause, sc scope, d int) statement {
	if g.chance(6) {
		q := sequence(append(cs, g.countOnly(sc, "a"))...)
		return statement{s: q.s, cols: scope{{name: "a", k: kInt}}, run: start(q.run)}
	}
	r, out, total := g.project("RETURN", sc, d, []string{"a", "b", "c"}[:1+g.draw(3)], 0)
	q := sequence(cs...)
	return statement{s: q.s + " " + r.s, cols: out, total: total, run: func(t *run) []row { return r.run(t, start(q.run)(t)) }}
}

// overScan draws an operator over a scan of every node that passes on scalars alone, the
// shape that runs in parallel workers: an aggregate, a sort, a DISTINCT, a SKIP or a LIMIT.
func (g *gen) overScan(d int) statement {
	g.scans++
	pp, sc := g.pattern(nil, nil, patternOptions{bare: true})
	if len(sc) == 0 { // the node has no name
		pp.nodes[0].v = "n0"
		pp.s, sc = "(n0)", scope{{name: "n0", k: kNode}}
	}
	m, sc := g.matchOf([]*pattern{pp}, []string{pp.s}, sc, sc, 0, false)
	cs := []clause{m}
	p := &projection{limit: -1}
	ss := make([]string, 1+g.draw(3))
	out := make(scope, 0, len(ss))
	for i := range ss {
		e := g.anyScalar(sc, 1)
		if a, ok := g.atom(pick[byte](g, kInt, kInt, kString), sc); ok && !e.reads && g.chance(50) {
			e = a
		}
		if a, ok := g.atom(kString, sc); ok && g.bulk && g.chance(50) {
			e = a
		}
		as := symbol{name: g.name("c"), k: e.k}
		p.cols, out = append(p.cols, column{e: e, as: as}), append(out, as)
		ss[i] = e.s + " AS " + as.name
	}
	node := sc[0]
	write := g.bulk && g.chance(40)
	if write {
		p.cols, out = append(p.cols, column{e: variable(node), as: node}), append(out, node)
		ss = append(ss, node.name)
	}
	cs = append(cs, clause{"WITH " + strings.Join(ss, ", "), p.rows})
	if write {
		c := g.bulkWrite(node, out)
		cs = append(cs, c, clause{"WITH *", same})
	}
	if g.chance(40) {
		var c clause
		c, out, _ = g.project("WITH", out, d, nil, 0)
		cs = append(cs, c)
	}
	st := g.finish(cs, out, d)
	st.write = write
	return st
}

// bulkWrite draws a write for every node of a scan, of the strings that the scan passed on.
func (g *gen) bulkWrite(n symbol, sc scope) clause {
	e := g.str(sc, 1)
	if a, ok := g.atom(kString, sc); ok {
		e = a
	}
	l := pick(g, labels...)
	text, make1 := fmt.Sprintf("SET %s.s = %s, %s:%s", n.name, e.s, n.name, l), func(t *run, w row) {
		x, _ := w[n.name].(*node)
		t.g.set(x, "s", e.f(t, w))
		x.labels[l] = true
	}
	switch g.draw(4) {
	case 1:
		text, make1 = fmt.Sprintf("CREATE (:%s {s: %s})", l, e.s), func(t *run, w row) { t.g.addNode([]string{l}, map[string]any{"s": e.f(t, w)}) }
	case 2:
		text, make1 = fmt.Sprintf("CREATE (%s)-[:S {s: %s}]->(:%s)", n.name, e.s, l), func(t *run, w row) {
			x, _ := w[n.name].(*node)
			t.g.addRel(x, "S", t.g.addNode([]string{l}, nil), map[string]any{"s": e.f(t, w)})
		}
	case 3:
		text, make1 = "DETACH DELETE "+n.name, func(t *run, w row) {
			x, _ := w[n.name].(*node)
			x.gone = true
			for _, r := range t.g.rs {
				r.gone = r.gone || r.a == x || r.b == x
			}
		}
		for i := range sc {
			sc[i].gone = sc[i].k == kNode
		}
	}
	return clause{text, func(t *run, ws []row) []row {
		for _, w := range ws {
			make1(t, w)
		}
		return ws
	}}
}

// overForms draws a grouping over nodes that come in several forms. A node is passed on, by a
// WITH, a list or a CALL, to a path of length zero or more from it: the end of that path is the node
// itself, in the form it was passed on, or one that the path has found, as the engine stores it. The
// two meet in a key, a DISTINCT or an aggregate (rmp #4149).
func (g *gen) overForms(d int, write bool) statement {
	g.forms = true
	g.scans++
	a := symbol{name: g.name("n"), k: kNode}
	pp := &pattern{s: "(" + a.name + ")", nodes: []*nodePattern{{v: a.name}}}
	m, sc := g.matchOf([]*pattern{pp}, []string{pp.s}, scope{a}, scope{a}, 0, false)
	cs := []clause{m}
	switch g.draw(5) {
	case 0:
		cs = append(cs, clause{"WITH " + a.name, same})
	case 1:
		var c clause
		c, sc, _ = g.project("WITH", sc, d, nil, 0)
		cs = append(cs, c)
	case 2: // out of a list of all of them
		l := g.name("c")
		cs = append(cs, clause{"WITH collect(" + a.name + ") AS " + l + " UNWIND " + l + " AS " + a.name, same})
	case 3:
		var c clause
		c, sc = g.unwind(sc, d)
		cs = append(cs, c)
	}
	if write {
		var c clause
		c, sc = g.writing(sc, d)
		cs = append(cs, c, g.carry(sc))
	}
	if xs := sc.of("n", true); len(xs) > 0 {
		x := g.choose(xs)
		rp := &relPattern{dir: pick[byte](g, '>', '<', '-'), hi: 1 + g.draw(2)}
		end := symbol{name: g.name("n"), k: kNode}
		p := &pattern{
			s:     "(" + x.name + ")" + arrow(rp.dir, fmt.Sprintf("*0..%d", rp.hi)) + "(" + end.name + ")",
			nodes: []*nodePattern{{v: x.name}, {v: end.name}}, rels: []*relPattern{rp},
		}
		var c clause
		c, sc = g.matchOf([]*pattern{p}, []string{p.s}, sc.with(end), scope{end}, d, g.chance(20))
		cs = append(cs, c)
	}
	if g.chance(40) {
		var c clause
		c, sc, _ = g.project("WITH", sc, d, nil, 0)
		cs = append(cs, c)
	}
	st := g.finish(cs, sc, d)
	st.write = write
	return st
}

func (g *gen) union(d int) statement {
	names := []string{"a", "b"}
	q1, o1 := g.body(nil, d, names, 0)
	g.scans = 0
	q2, o2 := g.body(nil, d, names, 0)
	all := g.chance(50)
	unordered := func(sc scope) bool { return len(sc.of("gN", true)) > 0 }
	if unordered(o1) || unordered(o2) {
		return g.finish(nil, nil, 0) // two lists without an order have no defined DISTINCT
	}
	word := " UNION "
	if all {
		word = " UNION ALL "
	}
	return statement{s: q1.s + word + q2.s, cols: o1, run: func(t *run) []row {
		out := append(slices.Clone(start(q1.run)(t)), start(q2.run)(t)...)
		if all {
			return out
		}
		return unique(out, names)
	}}
}
