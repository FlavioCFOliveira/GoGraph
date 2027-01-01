package cypherduel_test

import (
	"fmt"
	"slices"
	"strings"
)

// maxRows bounds the rows of one clause; a statement beyond it is dropped.
const maxRows = 30_000

// clause is a drawn clause: its text, and what it makes of the rows before it.
type clause struct {
	s   string
	run func(*run, []row) []row
}

// sequence runs clauses one after the other: each sees the graph as the one before left it.
func sequence(cs ...clause) clause {
	ss := make([]string, 0, len(cs))
	for _, c := range cs {
		if c.s != "" {
			ss = append(ss, c.s)
		}
	}
	return clause{strings.Join(ss, " "), func(t *run, ws []row) []row {
		for _, c := range cs {
			if ws = slices.Clone(c.run(t, ws)); len(ws) > maxRows {
				drop("too many rows")
			}
			reorder(t, ws)
		}
		return ws
	}}
}

func same(_ *run, ws []row) []row { return ws }

// carry passes every variable on, which a reading clause after a writing one needs.
func (g *gen) carry(sc scope) clause {
	if len(sc) == 0 {
		return clause{"WITH 1 AS one", same}
	}
	if g.chance(30) {
		return clause{"WITH *", same}
	}
	return clause{"WITH " + strings.Join(namesOf(sc), ", "), same}
}

func namesOf(sc scope) []string {
	names := make([]string, len(sc))
	for i, x := range sc {
		names[i] = x.name
	}
	return names
}

func (g *gen) match(sc scope, d int, optional bool) (clause, scope) {
	if len(sc.of("n", true)) > 0 && !g.wide && g.chance(12) {
		return g.shortest(sc, optional)
	}
	outer := sc
	var ps []*pattern
	var ss []string
	used := map[string]bool{}
	for range 1 + g.draw(5)/4 {
		o := patternOptions{hops: pick(g, 0, 1, 1, 2), name: g.chance(40), used: used}
		if g.wide {
			o.hops = min(o.hops, 1)
		}
		if xs := sc.of("n", true); len(xs) > 0 && (g.chance(65) || g.wide && g.scans > 0) {
			x := g.choose(xs)
			o.start = &x
			if o.hops == 0 && g.chance(80) {
				o.hops = 1
			}
		} else {
			if g.wide && g.scans > 0 {
				continue
			}
			g.scans++
		}
		var pp *pattern
		pp, sc = g.pattern(outer, sc, o)
		ps, ss = append(ps, pp), append(ss, pp.s)
	}
	if len(ps) == 0 {
		return g.unwind(sc, d)
	}
	return g.matchOf(ps, ss, sc, sc[len(outer):], d, optional)
}

func (g *gen) matchOf(ps []*pattern, ss []string, sc, fresh scope, d int, optional bool) (clause, scope) {
	s := "MATCH " + strings.Join(ss, ", ")
	if optional {
		s = "OPTIONAL " + s
	}
	where := g.filter(sc, d, 35)
	if where != nil {
		s += " WHERE " + where.s
	}
	return clause{s, func(t *run, ws []row) []row {
		var out []row
		for _, w := range ws {
			ms := match(t, w, ps, where)
			if len(ms) == 0 && optional {
				for _, x := range fresh {
					w = with(w, x.name, nil)
				}
				ms = []row{w}
			}
			out = append(out, ms...)
		}
		return out
	}}, sc
}

// filter draws the condition of a WHERE, or nil.
func (g *gen) filter(sc scope, d, percent int) *expression {
	if !g.chance(percent) {
		return nil
	}
	defer func(w bool) { g.where = w }(g.where)
	g.where = true
	q := g.boolean(sc, d)
	return &q
}

func (g *gen) unwind(sc scope, d int) (clause, scope) {
	l, x := g.list(sc, d), symbol{name: g.name("u"), k: kInt}
	if xs := sc.of("N", true); len(xs) > 0 && g.chance(60) {
		from := g.choose(xs)
		l, x = variable(from), symbol{name: g.name("n"), k: kNode, gone: from.gone}
	} else if xs := sc.of("n", true); len(xs) > 0 && g.chance(50) {
		l, x.gone = g.nodeList(sc, xs, d)
		x.name, x.k = g.name("n"), kNode
	}
	return clause{"UNWIND " + l.s + " AS " + x.name, func(t *run, ws []row) []row {
		var out []row
		for _, w := range ws {
			es, _ := elements(l.f(t, w))
			for _, e := range es {
				out = append(out, with(w, x.name, e))
			}
		}
		return out
	}}, sc.with(x)
}

// nodeList draws a list of nodes, in which one node may stand several times.
func (g *gen) nodeList(sc scope, xs []symbol, d int) (l expression, gone bool) {
	if ps := sc.of("p", true); len(ps) > 0 && g.chance(30) {
		p := g.choose(ps)
		return expression{s: "nodes(" + p.name + ")", k: kNodes, f: func(_ *run, w row) any {
			if v, ok := w[p.name].(path); ok {
				return v.nodes()
			}
			return nil
		}}, p.gone
	}
	if d > 0 && g.chance(30) {
		col := g.name("c")
		scans := g.scans
		body, out := g.body(sc, d-1, []string{col}, kNode)
		g.scans = scans
		return expression{s: "COLLECT { " + body.s + " }", k: kNodes, reads: true, f: func(t *run, w row) any {
			rows := body.run(t, []row{w})
			vs := make(bag, len(rows))
			for i, r := range rows {
				vs[i] = r[col]
			}
			return vs
		}}, out[0].gone
	}
	names := make([]string, 1+g.draw(3))
	for i := range names {
		x := g.choose(xs)
		names[i], gone = x.name, gone || x.gone
	}
	return expression{s: "[" + strings.Join(names, ", ") + "]", k: kNodes, f: func(_ *run, w row) any {
		vs := make([]any, len(names))
		for i, n := range names {
			vs[i] = w[n]
		}
		return vs
	}}, gone
}

// column is an item of a projection; group computes an aggregate.
type column struct {
	e     expression
	as    symbol
	group func(*run, []row) any
}

func distinct(vs []any) []any {
	seen := map[string]bool{}
	var out []any
	for _, v := range vs {
		if k := key(v); !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}

func (g *gen) aggregate(sc scope, d int) column {
	a := g.anyScalar(sc, d)
	if pool := sc.of("pnrpq", true); len(pool) > 0 && g.chance(60) {
		a = variable(g.choose(pool))
	} else if pool := sc.of("isd", false); len(pool) > 0 && g.chance(40) {
		a = variable(g.choose(pool))
	}
	once := a.k != kShortest && g.chance(35)
	values := func(t *run, ws []row) []any {
		var vs []any
		for _, w := range ws {
			if v := a.f(t, w); v != nil {
				vs = append(vs, v)
			}
		}
		if once {
			return distinct(vs)
		}
		return vs
	}
	arg := a.s
	if once {
		arg = "DISTINCT " + arg
	}
	col := func(k byte, text string, f func(vs []any) any) column {
		return column{e: expression{s: fmt.Sprintf(text, arg), k: k}, group: func(t *run, ws []row) any { return f(values(t, ws)) }}
	}
	count := func(vs []any) any { return int64(len(vs)) }
	c := g.draw(12)
	switch {
	case c < 2:
		return column{e: expression{s: "count(*)", k: kInt}, group: func(_ *run, ws []row) any { return int64(len(ws)) }}
	case c < 6:
		return col(kInt, pick(g, "count(%s)", "count(%s)", "count(%s) + 0", "coalesce(count(%s), 0)"), count)
	case a.k == kNode && c < 9:
		return col(kNodes, "collect(%s)", func(vs []any) any { return append(bag{}, vs...) })
	case a.k != kInt && a.k != kString && a.k != kDate:
		return col(kInt, "size(collect(%s))", count)
	case a.k == kInt && c < 8:
		return col(kBag, "collect(%s)", func(vs []any) any { return append(bag{}, vs...) })
	case a.k == kInt && c < 9:
		return col(kInt, "sum(%s)", func(vs []any) any { return sum(vs) })
	case a.k == kInt && c < 10:
		return col(kFloat, "avg(%s)", func(vs []any) any {
			if len(vs) == 0 {
				return nil
			}
			return float64(sum(vs)) / float64(len(vs))
		})
	}
	least := g.chance(50)
	fn := "max(%s)"
	if least {
		fn = "min(%s)"
	}
	return col(a.k, fn, func(vs []any) any {
		if len(vs) == 0 {
			return nil
		}
		if least {
			return slices.MinFunc(vs, compare)
		}
		return slices.MaxFunc(vs, compare)
	})
}

func sum(vs []any) int64 {
	var s int64
	for _, v := range vs {
		s += v.(int64)
	}
	return s
}

// sortKey orders the rows of a projection by one column, null last.
type sortKey struct {
	f    func(row) any
	desc bool
}

func (k sortKey) compare(a, b row) int {
	x, y := k.f(a), k.f(b)
	c := 0
	switch {
	case x == nil && y == nil:
	case x == nil:
		c = 1
	case y == nil:
		c = -1
	default:
		c = compare(x, y)
	}
	if k.desc {
		return -c
	}
	return c
}

// projection is a drawn WITH or RETURN.
type projection struct {
	cols     []column
	grouped  bool // it has an aggregate
	distinct bool
	keys     []sortKey // the order covers every column, or is empty
	skip     int
	limit    int // -1: none
	where    *expression
}

// project draws a projection. names, when not nil, gives the columns of a RETURN; only then
// kind may be kInt or kNode to ask for values of that kind. total reports that the rows have one defined order.
func (g *gen) project(word string, sc scope, d int, names []string, kind byte) (cl clause, out scope, total bool) {
	defer func(w bool) { g.where = w }(g.where)
	g.where = false // a pattern is no value of an item
	p := &projection{limit: -1}
	g.items(p, sc, d, names, kind)
	unordered, sortable, identity := false, true, true
	ss := make([]string, len(p.cols))
	for i, c := range p.cols {
		out = append(out, c.as)
		unordered = unordered || strings.IndexByte("gN", c.as.k) >= 0
		identity = identity && c.as.k != kShortest
		sortable = sortable && strings.IndexByte("ibsdnr", c.as.k) >= 0 && !c.as.gone
		if ss[i] = c.e.s; c.e.s != c.as.name {
			ss[i] += " AS " + c.as.name
		}
	}
	s := word + " "
	if p.distinct = !unordered && identity && g.chance(20); p.distinct {
		s += "DISTINCT "
	}
	s += strings.Join(ss, ", ")
	if sortable && g.chance(35) {
		s += g.order(p, out)
		total = true
	}
	if word == "WITH" {
		if p.where = g.filter(out, d, 25); p.where != nil {
			s += " WHERE " + p.where.s
		}
	}
	return clause{s, p.rows}, out, total && p.where == nil
}

func (g *gen) items(p *projection, sc scope, d int, names []string, kind byte) {
	n := 1 + g.draw(3)
	all := false
	if names != nil {
		n = len(names)
	} else if len(sc) > 0 && g.chance(40) {
		n, all = len(sc), true
	}
	aggregates := g.chance(35) || g.forms && kind == 0 && g.chance(60)
	seen := map[string]bool{}
	for i := range n {
		var c column
		both, same := expression{}, false
		if kind == 0 {
			both, same = g.afterDelete(sc)
		}
		switch {
		case kind != kNode && aggregates && (g.chance(45) || i == n-1 && !p.grouped):
			c = g.aggregate(sc, d)
			for kind == kInt && c.e.k != kInt {
				c = g.aggregate(nil, 0)
			}
			p.grouped = true
		case kind == kNode:
			c.e = constant(kNode, nil)
			if xs := sc.of("n", true); len(xs) > 0 {
				c.e = variable(g.choose(xs))
			}
			if e, ok := g.entity(kNode, sc, d); ok && g.chance(30) {
				c.e = e
			}
			c.as.gone = c.e.gone
		case kind != kInt && same:
			c.e = both
		case kind != kInt && len(sc) > 0 && g.chance(75):
			x := g.choose(sc)
			if all {
				x = sc[i]
			}
			c.e, c.as = variable(x), x
			if x.k == kShortest && (names != nil || aggregates) {
				c.e = expression{s: "length(" + x.name + ")", k: kInt, f: func(_ *run, w row) any {
					if q, ok := w[x.name].(path); ok {
						return int64(len(q.rs))
					}
					return nil
				}}
				c.as = symbol{}
			}
			if aggregates && (x.k == kBag || x.k == kNodes) { // two orders of one list are two groups
				c.e = apply(kInt, "size(%s)", func(vs []any) any { l, _ := elements(vs[0]); return int64(len(l)) }, variable(x))
				c.as = symbol{}
			}
		case kind == kInt:
			c.e = g.integer(sc, d)
		case g.chance(40):
			var ok bool
			if c.e, ok = g.entity(pick[byte](g, kNode, kNode, kRel), sc, d); !ok {
				c.e = g.anyScalar(sc, d)
			}
			c.as.gone = c.e.gone
		case g.chance(20):
			c.e = g.boolean(sc, d)
		default:
			c.e = g.anyScalar(sc, d)
		}
		c.as.k = c.e.k
		if names != nil {
			c.as.name = names[i]
		} else if c.as.name == "" || seen[c.as.name] || g.chance(15) {
			c.as.name = g.name("c")
		}
		seen[c.as.name] = true
		p.cols = append(p.cols, c)
	}
}

func (g *gen) order(p *projection, out scope) string {
	left := slices.Clone(out)
	var ss []string
	for len(left) > 0 {
		i := g.draw(len(left))
		x := left[i]
		left = slices.Delete(left, i, i+1)
		k, s := sortKey{f: func(w row) any { return w[x.name] }, desc: g.chance(40)}, x.name
		if x.k == kNode || x.k == kRel {
			s += ".i"
			k.f = func(w row) any { return property(w[x.name], "i") }
		}
		if k.desc {
			s += " DESC"
		}
		ss, p.keys = append(ss, s), append(p.keys, k)
	}
	s := " ORDER BY " + strings.Join(ss, ", ")
	if g.chance(35) {
		p.skip = g.draw(4)
		s += fmt.Sprintf(" SKIP %d", p.skip)
	}
	if g.chance(40) {
		p.limit = g.draw(5)
		s += fmt.Sprintf(" LIMIT %d", p.limit)
	}
	return s
}

func (p *projection) rows(t *run, ws []row) []row {
	var out []row
	if p.grouped {
		out = p.groups(t, ws)
	} else {
		for _, w := range ws {
			o := row{}
			for _, c := range p.cols {
				o[c.as.name] = c.e.f(t, w)
			}
			out = append(out, o)
		}
	}
	if p.distinct {
		out = unique(out, p.names())
	}
	if len(p.keys) > 0 {
		for _, w := range out { // the engine reads every key, also of a single row, which is never compared
			for _, k := range p.keys {
				k.f(w)
			}
		}
		slices.SortStableFunc(out, func(a, b row) int {
			for _, k := range p.keys {
				if c := k.compare(a, b); c != 0 {
					return c
				}
			}
			return 0
		})
		out = out[min(p.skip, len(out)):]
		if p.limit >= 0 {
			out = out[:min(p.limit, len(out))]
		}
	}
	if p.where != nil {
		out = slices.DeleteFunc(out, func(w row) bool { return p.where.f(t, w) != true })
	}
	return out
}

func (p *projection) names() []string {
	names := make([]string, len(p.cols))
	for i, c := range p.cols {
		names[i] = c.as.name
	}
	return names
}

func (p *projection) groups(t *run, ws []row) []row {
	type group struct {
		o  row
		ws []row
	}
	byKey, order, plain := map[string]*group{}, []*group{}, false
	for _, c := range p.cols {
		plain = plain || c.group == nil
	}
	for _, w := range ws {
		k, o := "", row{}
		for _, c := range p.cols {
			if c.group == nil {
				o[c.as.name] = c.e.f(t, w)
				k += key(o[c.as.name]) + "|"
			}
		}
		if byKey[k] == nil {
			byKey[k] = &group{o: o}
			order = append(order, byKey[k])
		}
		byKey[k].ws = append(byKey[k].ws, w)
	}
	if len(order) == 0 && !plain {
		order = append(order, &group{o: row{}})
	}
	out := make([]row, len(order))
	for i, gr := range order {
		for _, c := range p.cols {
			if c.group != nil {
				gr.o[c.as.name] = c.group(t, gr.ws)
			}
		}
		out[i] = gr.o
	}
	return out
}

func unique(ws []row, names []string) []row {
	seen := map[string]bool{}
	var out []row
	for _, w := range ws {
		k := ""
		for _, n := range names {
			k += key(w[n]) + "|"
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, w)
		}
	}
	return out
}

// countOnly draws a LIMIT or a SKIP without an order, and counts what is left: which rows
// they are is open, their number is not.
func (g *gen) countOnly(sc scope, name string) clause {
	k, limit, word, what := g.draw(6), g.chance(60), "SKIP", "1 AS one"
	if limit {
		word = "LIMIT"
	}
	if len(sc) > 0 {
		what = g.choose(sc).name
	}
	return clause{fmt.Sprintf("WITH %s %s %d RETURN count(*) AS %s", what, word, k, name), func(_ *run, ws []row) []row {
		n := max(0, len(ws)-k)
		if limit {
			n = min(len(ws), k)
		}
		return []row{{name: int64(n)}}
	}}
}

// reading draws one reading clause.
func (g *gen) reading(sc scope, d int) (clause, scope) {
	switch c := g.draw(20); {
	case c < 8 || len(sc) == 0:
		return g.match(sc, d, false)
	case c < 13:
		return g.match(sc, d, true)
	case c < 14:
		return g.unwind(sc, d)
	case c < 16 && d > 0:
		return g.call(sc, d-1)
	}
	cl, out, _ := g.project("WITH", sc, d, nil, 0)
	return cl, out
}

// call draws a CALL that reads, with one branch or a UNION of two.
func (g *gen) call(sc scope, d int) (clause, scope) {
	x := symbol{name: g.name("c"), k: kInt}
	if g.chance(35) {
		x.k = kNode
	}
	branch := func() clause {
		in := scope{}
		for _, y := range sc {
			if g.chance(70) {
				in = append(in, y)
			}
		}
		b, cols := g.body(in, d, []string{x.name}, x.k)
		x.gone = x.gone || cols[0].gone
		s := b.s
		if len(in) > 0 {
			s = "WITH " + strings.Join(namesOf(in), ", ") + " " + s
		}
		return clause{s, func(t *run, ws []row) []row {
			o := row{}
			for _, y := range in {
				o[y.name] = ws[0][y.name]
			}
			return b.run(t, []row{o})
		}}
	}
	bs := []clause{branch()}
	s, all := bs[0].s, false
	if g.chance(35) {
		bs = append(bs, branch())
		word := " UNION "
		if all = g.chance(50); all {
			word = " UNION ALL "
		}
		s += word + bs[1].s
	}
	return clause{"CALL { " + s + " }", func(t *run, ws []row) []row {
		out := make([]row, 0, len(ws))
		for _, w := range ws {
			var vs []any
			for _, b := range bs {
				for _, r := range b.run(t, []row{w}) {
					vs = append(vs, r[x.name])
				}
			}
			if len(bs) > 1 && !all {
				vs = distinct(vs)
			}
			for _, v := range vs {
				out = append(out, with(w, x.name, v))
			}
		}
		return out
	}}, sc.with(x)
}

// body draws one or two reading clauses and a RETURN of the columns names.
func (g *gen) body(sc scope, d int, names []string, kind byte) (clause, scope) {
	cs := make([]clause, 0, 3)
	for range 1 + g.draw(2) {
		var c clause
		c, sc = g.reading(sc, d)
		cs = append(cs, c)
	}
	if kind == kInt && g.chance(8) {
		return sequence(append(cs, g.countOnly(sc, names[0]))...), scope{{name: names[0], k: kInt}}
	}
	r, out, _ := g.project("RETURN", sc, d, names, kind)
	return sequence(append(cs, r)...), out
}
