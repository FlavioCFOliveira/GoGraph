package cyphergen

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
)

// scope_gen.go — draws the statements of the scope profile. Names come from a
// small pool, and a name that a WITH dropped is preferred, so that statements bind,
// drop and bind again.

type scopeGen struct {
	r       *rand.Rand
	vars    scopeVars
	dropped []string
	wrote   bool // an earlier clause set the property w
}

// GenScope draws a statement of the scope profile with up to size clauses before
// its RETURN.
func GenScope(r *rand.Rand, size int) *ScopeQuery {
	for {
		if r.IntN(100) < 6 {
			if q := genUnion(r); q.valid() {
				return q
			}
			continue
		}
		g := &scopeGen{r: r, vars: scopeVars{}}
		q := &ScopeQuery{}
		for i := range 1 + r.IntN(size) {
			q.clauses = append(q.clauses, g.clause(i == 0, q.clauses)...)
		}
		if g.chance(12) { // a count alone, which an engine may answer without its rows
			q.clauses = append(q.clauses, &cProj{ret: true, items: []scopeItem{{x: &xAgg{name: "count"}, alias: "n"}}, skip: -1, limit: -1})
		} else {
			q.clauses = append(q.clauses, g.projection(true))
		}
		if _, _, ok := q.check(); ok {
			return q
		}
	}
}

// GenScopeShapes draws statements that the evaluator decides over g until each of
// shapes is held by at least each of them, or a bounded search ends, and returns
// those that a shape needed.
func GenScopeShapes(r *rand.Rand, g *ScopeGraph, size int, shapes []string, each int) []*ScopeQuery {
	const tries = 30000
	lack := map[string]int{}
	for _, s := range shapes {
		lack[s] = each
	}
	var out []*ScopeQuery
	for i := 0; i < tries && len(lack) > 0; i++ {
		q := GenScope(r, size)
		held := q.Shapes()
		if !slices.ContainsFunc(held, func(s string) bool { return lack[s] > 0 }) || !q.decided(g) {
			continue
		}
		out = append(out, q)
		for _, s := range held {
			if n, ok := lack[s]; ok {
				if lack[s] = n - 1; n == 1 {
					delete(lack, s)
				}
			}
		}
	}
	return out
}

// decided reports whether openCypher fixes the outcome of the statement over g.
func (q *ScopeQuery) decided(g *ScopeGraph) bool {
	if q.Undefined() {
		return true
	}
	_, err := q.Eval(g)
	return err == nil || errors.Is(err, errScopeFails)
}

func (q *ScopeQuery) valid() bool {
	_, _, ok := q.check()
	return ok
}

func (g *scopeGen) chance(percent int) bool { return g.r.IntN(100) < percent }

func pickOf[T any](r *rand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

func (g *scopeGen) named(t scopeType) []string {
	var out []string
	for _, v := range slices.Sorted(maps.Keys(g.vars)) {
		if g.vars[v] == t {
			out = append(out, v)
		}
	}
	return out
}

var scopeNames = map[scopeType][]string{
	tyNode: {"a", "b", "c"}, tyRel: {"r", "s"}, tyRels: {"rs", "r"}, tyPath: {"p", "q"}, tyInt: {"x", "y", "a", "k"},
	tyVal: {"v", "y", "a", "k"},
}

// fresh returns a name that is not in scope.
func (g *scopeGen) fresh(t scopeType) string {
	pool := scopeNames[t]
	if g.chance(20) {
		pool = []string{"a", "b", "c", "r", "s", "p", "x"} // a name that suggests another kind
	}
	if len(g.dropped) > 0 && g.chance(55) {
		pool = g.dropped
	}
	for range 6 {
		if v := pickOf(g.r, pool...); g.vars[v] == tyAny {
			return v
		}
	}
	for i := 0; ; i++ {
		if v := fmt.Sprintf("v%d", i); g.vars[v] == tyAny {
			return v
		}
	}
}

func (g *scopeGen) inner() *scopeGen {
	return &scopeGen{r: g.r, vars: maps.Clone(g.vars), dropped: g.dropped, wrote: g.wrote}
}

func (g *scopeGen) clause(first bool, before []scopeClause) []scopeClause {
	updated := len(before) > 0 && writesGraph(before[len(before)-1])
	if !first && g.chance(22) {
		// Rename what is in scope before the next clause, so that names and bindings
		// come apart.
		out := []scopeClause{g.renames()}
		if c := g.update(); c != nil && g.chance(60) {
			g.wrote = true
			return append(out, c)
		}
		return append(out, g.call())
	}
	if updated && g.chance(12) || !updated && g.wrote && !first && g.chance(35) {
		if c := g.update(); c != nil {
			return []scopeClause{c}
		}
	}
	if !first && len(g.dropped) > 0 && g.chance(30) {
		if p, ok := before[len(before)-1].(*cProj); ok && p != nil {
			return []scopeClause{g.match(true, true), g.match(false, true)}
		}
	}
	if !updated && g.chance(9) {
		c := &cUnwind{x: g.mixedList(), v: g.fresh(tyVal)}
		g.vars[c.v] = tyVal
		return []scopeClause{c}
	}
	switch n := g.r.IntN(100); {
	case updated, !first && n < 36:
		return []scopeClause{g.projection(false)}
	case !first && n < 50, first && n < 8:
		if c := g.update(); c != nil {
			g.wrote = true
			return []scopeClause{c}
		}
	case n < 58:
		if x, t := g.list(); x != nil {
			c := &cUnwind{x: x, v: g.fresh(elemOf[t])}
			g.vars[c.v] = elemOf[t]
			return []scopeClause{c}
		}
	case !first && n < 67:
		return []scopeClause{g.call()}
	}
	return []scopeClause{g.match(g.chance(30), true)}
}

// renames draws a WITH that carries the variables in scope under names that others
// had, whatever their kind.
func (g *scopeGen) renames() scopeClause {
	c := &cProj{skip: -1, limit: -1}
	names := slices.Sorted(maps.Keys(g.vars))
	next := scopeVars{}
	for _, v := range names {
		if !g.chance(75) {
			continue
		}
		alias := v
		if g.chance(60) {
			alias = pickOf(g.r, append([]string{"a", "b", "c", "r", "s", "p", "x"}, names...)...)
		}
		if next[alias] == tyAny {
			c.items = append(c.items, scopeItem{x: xVar(v), alias: alias})
			next[alias] = g.vars[v]
		}
	}
	if len(c.items) == 0 {
		c.items = []scopeItem{{x: xInt(1), alias: "x"}}
		next["x"] = tyInt
	}
	for _, v := range names {
		if next[v] == tyAny && !slices.Contains(g.dropped, v) {
			g.dropped = append(slices.Clone(g.dropped), v)
		}
	}
	g.dropped = slices.DeleteFunc(slices.Clone(g.dropped), func(v string) bool { return next[v] != tyAny })
	g.vars = next
	return c
}

func (g *scopeGen) match(optional, where bool) *cMatch {
	c := &cMatch{optional: optional}
	used := map[string]bool{}
	for range 1 + g.r.IntN(5)/4 {
		c.paths = append(c.paths, g.path(used, true, 2))
	}
	g.pathProps(c.paths)
	if where && g.chance(30) {
		c.where = g.boolean(2)
	}
	return c
}

// path draws a path pattern and binds its variables. With open unset it names
// only variables that are in scope.
func (g *scopeGen) path(used map[string]bool, open bool, maxHops int) *scopePath {
	p := &scopePath{}
	unnamed := g.chance(30) // no node has a name
	node := func() {
		n := &scopeNode{}
		if unnamed {
			p.nodes = append(p.nodes, n)
			return
		}
		if ints := g.named(tyInt); len(ints) > 0 && g.chance(1) {
			n.v = pickOf(g.r, ints...) // a number is not a node
		} else if bound := g.named(tyNode); len(bound) > 0 && g.chance(45) {
			n.v = pickOf(g.r, bound...)
		} else if open && g.chance(65) {
			n.v = g.fresh(tyNode)
			g.vars[n.v] = tyNode
		}
		if g.chance(15) {
			n.label = pickOf(g.r, "A", "B")
		}
		p.nodes = append(p.nodes, n)
	}
	node()
	hops := g.r.IntN(maxHops + 1)
	if !open || maxHops == 1 {
		hops = max(hops, 1)
	}
	for range hops {
		r := &scopeRel{dir: pickOf(g.r, 1, 1, 0, 0, -1)}
		if g.chance(15) {
			r.typ = pickOf(g.r, "R", "S")
		}
		bound := slices.DeleteFunc(g.named(tyRel), func(v string) bool { return used[v] })
		lists := slices.DeleteFunc(g.named(tyRels), func(v string) bool { return used[v] })
		switch {
		case len(lists) > 0 && g.chance(40):
			r.varlen, r.lo, r.hi, r.v = true, -1, -1, pickOf(g.r, lists...)
			r.typ = ""
		case len(bound) > 0 && g.chance(45):
			r.v = pickOf(g.r, bound...)
		case g.chance(25):
			r.varlen, r.lo, r.hi = true, g.r.IntN(2), 1+g.r.IntN(2)
			if open && g.chance(35) {
				r.v = g.fresh(tyRels)
				g.vars[r.v] = tyRels
			}
		case open && g.chance(45):
			r.v = g.fresh(tyRel)
			g.vars[r.v] = tyRel
		}
		used[r.v] = true
		p.rels = append(p.rels, r)
		node()
	}
	if open && g.chance(30) {
		p.v = g.fresh(tyPath)
		g.vars[p.v] = tyPath
	}
	return p
}

// pathProps gives some elements a property map, once every variable of the
// clause is known.
func (g *scopeGen) pathProps(paths []*scopePath) {
	props := func(self string) []scopeProp {
		if !g.chance(10) {
			return nil
		}
		var x scopeExpr = xInt(1 + g.r.IntN(3))
		if owners := slices.DeleteFunc(append(g.named(tyNode), g.named(tyRel)...), func(v string) bool { return v == self }); len(owners) > 0 && g.chance(70) {
			x = xProp{v: pickOf(g.r, owners...), key: g.key()}
		} else if ints := g.named(tyInt); len(ints) > 0 && g.chance(60) {
			x = xVar(pickOf(g.r, ints...))
		}
		return []scopeProp{{key: g.key(), x: x}}
	}
	for _, p := range paths {
		for _, n := range p.nodes {
			n.props = props(n.v)
		}
		for _, r := range p.rels {
			r.props = props(r.v)
		}
	}
}

func (g *scopeGen) key() string {
	if g.wrote && g.chance(50) {
		return "w"
	}
	return pickOf(g.r, "k", "k", "j", "i")
}

// owner returns a node or relationship variable, sometimes one that a WITH
// dropped, or "".
func (g *scopeGen) owner() string {
	if len(g.dropped) > 0 && g.chance(5) {
		return pickOf(g.r, g.dropped...)
	}
	if vs := append(g.named(tyNode), g.named(tyRel)...); len(vs) > 0 {
		return pickOf(g.r, vs...)
	}
	return ""
}

func (g *scopeGen) integer(depth int) scopeExpr {
	for range 4 {
		switch g.r.IntN(12) {
		case 0, 1, 2, 3:
			if v := g.owner(); v != "" {
				return xProp{v: v, key: g.key()}
			}
		case 4, 5:
			if vs := g.named(tyInt); len(vs) > 0 {
				return xVar(pickOf(g.r, vs...))
			}
		case 6:
			if vs := g.named(tyPath); len(vs) > 0 {
				return &xFn{name: "length", args: []scopeExpr{xVar(pickOf(g.r, vs...))}}
			}
		case 7:
			if vs := append(g.named(tyNode), g.named(tyRel)...); len(vs) > 0 {
				return &xFn{name: "id", args: []scopeExpr{xVar(pickOf(g.r, vs...))}}
			}
		case 8:
			if depth > 0 {
				return &xBin{op: "+", l: g.integer(depth - 1), r: xInt(1)}
			}
		case 9:
			if depth > 0 {
				return &xSub{kind: "COUNT", body: g.body()}
			}
		case 10:
			if x, _ := g.list(); x != nil && depth > 0 {
				return &xFn{name: "size", args: []scopeExpr{x}}
			}
		case 11:
			if depth > 0 {
				return &xFn{name: "coalesce", args: []scopeExpr{g.integer(depth - 1), xInt(0)}}
			}
		}
	}
	return xInt(1 + g.r.IntN(3))
}

// body draws the MATCH clauses of an EXISTS or COUNT subquery.
func (g *scopeGen) body() []scopeClause {
	in := g.inner()
	out := []scopeClause{in.match(false, true)}
	if g.chance(20) {
		out = append(out, in.innerWith(g.vars), in.match(false, true))
	} else if g.chance(20) {
		out = append(out, in.match(false, true))
	}
	return out
}

func (g *scopeGen) boolean(depth int) scopeExpr {
	if depth > 0 {
		switch g.r.IntN(10) {
		case 9:
			if src, t := g.list(); src != nil {
				in := g.inner()
				q := &xQuant{kind: pickOf(g.r, "any", "all", "none", "single"), v: g.compVar(elemOf[t]), src: src}
				in.vars[q.v] = elemOf[t]
				q.where = in.boolean(0)
				return q
			}
		case 0, 1:
			return &xBin{op: "AND", l: g.boolean(depth - 1), r: g.boolean(depth - 1)}
		case 2:
			return &xBin{op: "OR", l: g.boolean(depth - 1), r: g.boolean(depth - 1)}
		case 3:
			return &xNot{x: g.boolean(depth - 1)}
		case 4:
			return &xSub{kind: "EXISTS", body: g.body()}
		case 5:
			if len(g.named(tyNode)) > 0 {
				return &xPattern{path: g.path(map[string]bool{}, false, 1)}
			}
		}
	}
	entities := g.named(tyNode)
	if rels := g.named(tyRel); len(entities) == 0 || len(rels) > 1 && g.chance(30) {
		entities = rels
	}
	switch g.r.IntN(8) {
	case 0, 1:
		if v := g.owner(); v != "" {
			return &xIsNull{x: xProp{v: v, key: g.key()}, not: g.chance(50)}
		}
	case 2:
		if len(entities) > 1 {
			return &xBin{op: pickOf(g.r, "=", "<>"), l: xVar(pickOf(g.r, entities...)), r: xVar(pickOf(g.r, entities...))}
		}
	case 3:
		if vs := slices.Sorted(maps.Keys(g.vars)); len(vs) > 0 {
			return &xIsNull{x: xVar(pickOf(g.r, vs...)), not: g.chance(50)}
		}
	case 4:
		if vs := g.named(tyNode); len(vs) > 0 {
			return xLabel{v: pickOf(g.r, vs...), label: pickOf(g.r, "A", "B")}
		}
	}
	return &xBin{op: pickOf(g.r, "=", "=", "<>", "<", ">="), l: g.integer(depth), r: g.integer(0)}
}

// list draws a list of nodes, relationships or integers, or nil.
func (g *scopeGen) list() (scopeExpr, scopeType) {
	switch g.r.IntN(7) {
	case 6:
		if vs := g.named(tyRel); len(vs) > 0 {
			l := xList{xVar(pickOf(g.r, vs...))}
			if g.chance(50) {
				l = append(l, xVar(pickOf(g.r, vs...)))
			}
			return l, tyRels
		}
	case 0:
		if vs := g.named(tyPath); len(vs) > 0 {
			if g.chance(60) {
				return &xFn{name: "nodes", args: []scopeExpr{xVar(pickOf(g.r, vs...))}}, tyNodes
			}
			return &xFn{name: "relationships", args: []scopeExpr{xVar(pickOf(g.r, vs...))}}, tyRels
		}
	case 1:
		if vs := g.named(tyNode); len(vs) > 0 {
			return xList{xVar(pickOf(g.r, vs...)), xVar(pickOf(g.r, vs...))}, tyNodes
		}
	case 2:
		if vs := append(g.named(tyRels), g.named(tyNodes)...); len(vs) > 0 {
			v := pickOf(g.r, vs...)
			return xVar(v), g.vars[v]
		}
	case 3:
		return g.patternComp(), tyInts
	case 4:
		if src, t := g.list(); src != nil {
			in := g.inner()
			c := &xComp{src: src, v: g.compVar(elemOf[t])}
			in.vars[c.v] = elemOf[t]
			if g.chance(30) {
				c.where = in.boolean(0)
			}
			c.out = in.integer(0)
			return c, tyInts
		}
	}
	return xList{xInt(1), xInt(2)}, tyInts
}

// compVar returns the name of a local variable, sometimes one it shadows.
func (g *scopeGen) compVar(t scopeType) string {
	if vs := slices.Sorted(maps.Keys(g.vars)); len(vs) > 0 && g.chance(35) {
		return pickOf(g.r, vs...)
	}
	return g.fresh(t)
}

func (g *scopeGen) patternComp() scopeExpr {
	in := g.inner()
	c := &xPatComp{path: in.path(map[string]bool{}, true, 1)}
	in.pathProps([]*scopePath{c.path})
	if g.chance(30) {
		c.where = in.boolean(0)
	}
	c.out = in.integer(0)
	return c
}

func (g *scopeGen) call() scopeClause {
	c := &cCall{}
	in := &scopeGen{r: g.r, vars: scopeVars{}, wrote: g.wrote}
	for _, v := range slices.Sorted(maps.Keys(g.vars)) {
		if g.chance(45) {
			c.imports = append(c.imports, v)
			in.vars[v] = g.vars[v]
		} else {
			in.dropped = append(in.dropped, v)
		}
	}
	if g.chance(70) {
		c.body = append(c.body, in.match(g.chance(25), true))
	}
	writes := g.chance(40)
	if writes {
		if u := in.update(); u != nil {
			c.body = append(c.body, u)
			g.wrote = true
			if g.chance(45) {
				return c
			}
		}
	}
	if len(c.body) == 0 {
		c.body = append(c.body, in.match(false, true))
	}
	name := g.fresh(tyInt)
	it := scopeItem{alias: name}
	if g.chance(50) {
		it.x = in.aggregate()
	} else {
		it.x = in.integer(1)
	}
	c.body = append(c.body, &cProj{ret: true, items: []scopeItem{it}, skip: -1, limit: -1})
	g.vars[name] = tyInt
	return c
}

func (g *scopeGen) aggregate() scopeExpr {
	switch g.r.IntN(6) {
	case 0, 1, 2:
		return &xAgg{name: "count"}
	case 3:
		return &xAgg{name: "count", distinct: g.chance(50), arg: g.integer(0)}
	case 4:
		return &xAgg{name: "collect", arg: g.integer(0)}
	}
	return &xAgg{name: pickOf(g.r, "sum", "min", "max"), arg: g.integer(0)}
}

func (g *scopeGen) foreach() scopeClause {
	entities := append(g.named(tyNode), g.named(tyRel)...)
	if len(entities) == 0 {
		return nil
	}
	if g.chance(45) {
		return &cSet{v: pickOf(g.r, entities...), key: "w", x: xInt(5 + g.r.IntN(3))}
	}
	x, t := g.list()
	if x == nil {
		return nil
	}
	c := &cForeach{v: g.compVar(elemOf[t]), list: x}
	in := g.inner()
	in.vars[c.v] = elemOf[t]
	if t == tyNodes || t == tyRels {
		c.body = []scopeClause{&cSet{v: c.v, key: "w", x: xInt(5)}}
		return c
	}
	entities = append(in.named(tyNode), in.named(tyRel)...)
	if len(entities) == 0 {
		return nil
	}
	c.body = []scopeClause{&cSet{v: pickOf(g.r, entities...), key: "w", x: pickOf[scopeExpr](g.r, xInt(5), xVar(c.v))}}
	return c
}

// projection draws WITH, or RETURN when ret is set, and leaves its variables in
// scope.
func (g *scopeGen) projection(ret bool) scopeClause {
	c := &cProj{ret: ret, skip: -1, limit: -1}
	next := scopeVars{}
	add := func(x scopeExpr, alias string, t scopeType) {
		if _, dup := next[alias]; !dup {
			c.items = append(c.items, scopeItem{x: x, alias: alias})
			next[alias] = t
		}
	}
	names := slices.Sorted(maps.Keys(g.vars))
	aggregates := g.chance(25)
	if len(names) > 0 && g.chance(10) && !aggregates {
		c.star = true
		next = maps.Clone(g.vars)
	} else {
		for _, v := range names {
			if !g.chance(45) {
				continue
			}
			alias := v
			if g.chance(12) {
				alias = pickOf(g.r, names...)
			}
			add(xVar(v), alias, g.vars[v])
		}
	}
	for i := 0; i < 1+g.r.IntN(2) && (len(next) == 0 || g.chance(50)); i++ {
		alias := g.fresh(tyInt)
		if len(names) > 0 && g.chance(35) {
			alias = pickOf(g.r, names...)
		}
		if g.chance(25) {
			if x, t := g.list(); x != nil {
				add(x, alias, t)
				continue
			}
		}
		add(g.integer(1), alias, tyInt)
	}
	if starts := g.named(tyNode); ret && len(starts) > 0 && g.vars["m"] == tyAny && g.chance(3) {
		// Two comprehensions that give one name to their other end.
		for _, alias := range []string{"l1", "l2"} {
			c := &xPatComp{out: xProp{v: "m", key: g.key()}, path: &scopePath{
				nodes: []*scopeNode{{v: pickOf(g.r, starts...)}, {v: "m"}}, rels: []*scopeRel{{dir: pickOf(g.r, 1, -1, 0)}},
			}}
			add(c, alias, tyInts)
		}
	}
	if !g.typedItems(aggregates, add) && aggregates {
		x := g.aggregate()
		t := tyInt
		if a, ok := x.(*xAgg); ok && a.name == "collect" {
			t = tyInts
		}
		add(x, g.fresh(tyInt), t)
	}
	if g.wrote && g.chance(25) { // read what the write changed through a list
		var src scopeExpr
		if vs := g.named(tyPath); len(vs) > 0 {
			src = &xFn{name: "nodes", args: []scopeExpr{xVar(pickOf(g.r, vs...))}}
		} else if vs := g.named(tyNode); len(vs) > 0 {
			src = xList{xVar(pickOf(g.r, vs...))}
		}
		if src != nil {
			add(&xComp{v: "e", src: src, out: xProp{v: "e", key: "w"}}, "l3", tyInts)
		}
	}
	c.distinct = !aggregates && g.chance(15)
	see := &scopeGen{r: g.r, vars: maps.Clone(next), dropped: g.dropped, wrote: g.wrote}
	if !aggregates && !c.distinct {
		see.vars = maps.Clone(g.vars)
		maps.Copy(see.vars, next)
	} else {
		for _, v := range names {
			if _, kept := next[v]; !kept {
				see.dropped = append(slices.Clone(see.dropped), v)
			}
		}
	}
	if g.chance(30) {
		c.order = append(c.order, scopeSort{x: see.integer(1), desc: g.chance(40)})
		if x := see.typedExpr(); x != nil && g.chance(60) {
			c.order[0].x = x
		}
		if g.chance(50) {
			c.order = append(c.order, scopeSort{x: see.integer(0)})
		}
		if g.chance(60) {
			c.limit = 1 + g.r.IntN(2)
		}
		if g.chance(20) {
			c.skip = 1
		}
	}
	if !ret && g.chance(45) {
		c.where = see.boolean(1)
		if x := see.typedBoolean(); x != nil && g.chance(50) {
			c.where = x
			if g.chance(25) {
				c.where = &xBin{op: pickOf(g.r, "AND", "OR"), l: x, r: see.boolean(0)}
			}
		}
		if g.chance(20) {
			c.where = &xSub{kind: "EXISTS", body: see.body()}
		}
	}
	for _, v := range names {
		if _, kept := next[v]; !kept && !slices.Contains(g.dropped, v) {
			g.dropped = append(g.dropped, v)
		}
	}
	g.dropped = slices.DeleteFunc(slices.Clone(g.dropped), func(v string) bool { return next[v] != tyAny })
	g.vars = next
	return c
}

// GenScopeJoin draws a join between a node property and a relationship or node
// property over the arms of ScopeJoinGraph.
func GenScopeJoin(r *rand.Rand) *ScopeQuery {
	key := func(vs ...string) scopeExpr { return xProp{v: pickOf(r, vs...), key: pickOf(r, "k", "j", "i")} }
	left := &cMatch{paths: []*scopePath{{nodes: []*scopeNode{{v: "a", label: pickOf(r, "K", "J"), props: []scopeProp{{key: "k", x: xInt(r.IntN(70))}}}}}}}
	hop := &scopePath{
		nodes: []*scopeNode{{v: "b", label: pickOf(r, "J", "")}, {v: "c", label: pickOf(r, "K", "")}},
		rels:  []*scopeRel{{v: "r", typ: pickOf(r, "T", ""), dir: pickOf(r, 1, 1, -1, 0)}},
	}
	join := &xBin{op: "=", l: key("r", "r", "b", "c"), r: xProp{v: "a", key: pickOf(r, "k", "j")}}
	if r.IntN(2) == 0 {
		join.l, join.r = join.r, join.l
	}
	q := &ScopeQuery{}
	switch r.IntN(4) {
	case 0:
		q.clauses = []scopeClause{&cMatch{paths: append(left.paths, hop), where: join}}
	case 1:
		q.clauses = []scopeClause{&cMatch{paths: []*scopePath{hop}}, &cMatch{paths: left.paths, where: join}}
	default:
		q.clauses = []scopeClause{left, &cMatch{optional: r.IntN(3) == 0, paths: []*scopePath{hop}, where: join}}
	}
	ret := &cProj{ret: true, skip: -1, limit: -1}
	for i, x := range []scopeExpr{xProp{v: "a", key: "k"}, xProp{v: "b", key: "k"}, xProp{v: "r", key: "j"}, xProp{v: "c", key: "j"}} {
		ret.items = append(ret.items, scopeItem{x: x, alias: fmt.Sprintf("v%d", i)})
	}
	q.clauses = append(q.clauses, ret)
	return q
}

// ScopeJoinGraph returns n relationships :T, each between a node :J and a node :K
// of its own: arms large enough for the engine to hash them.
func ScopeJoinGraph(n int) *ScopeGraph {
	g := &ScopeGraph{}
	for i := range int64(n) {
		g.Nodes = append(g.Nodes,
			ScopeGraphNode{Label: "J", Props: map[string]any{"i": 2 * i, "k": i, "j": i}},
			ScopeGraphNode{Label: "K", Props: map[string]any{"i": 2*i + 1, "k": i, "j": i + 1}})
		g.Rels = append(g.Rels, ScopeGraphRel{Src: int(2 * i), Dst: int(2*i + 1), Type: "T", Props: map[string]any{"i": i, "k": i + 1, "j": i}})
	}
	return g
}

// ScopeGraphs returns small graphs, the smallest first: two nodes joined both ways,
// a ring, one drawn from r with a self-loop and parallel relationships, and
// ScopeMultigraph.
func ScopeGraphs(r *rand.Rand) []*ScopeGraph {
	two := &ScopeGraph{
		Nodes: []ScopeGraphNode{{Label: "A", Props: map[string]any{"i": int64(0), "k": int64(1)}}, {Label: "B", Props: map[string]any{"i": int64(1), "k": int64(2), "j": int64(1)}}},
		Rels: []ScopeGraphRel{
			{Src: 0, Dst: 1, Type: "R", Props: map[string]any{"i": int64(0), "k": int64(1)}},
			{Src: 1, Dst: 0, Type: "S", Props: map[string]any{"i": int64(1), "j": int64(2)}},
		},
	}
	ring := &ScopeGraph{}
	for i := range 4 {
		ring.Nodes = append(ring.Nodes, ScopeGraphNode{Label: "A", Props: map[string]any{"i": int64(i), "k": int64(i)}})
		ring.Rels = append(ring.Rels, ScopeGraphRel{Src: i, Dst: (i + 1) % 4, Type: "R", Props: map[string]any{"i": int64(i), "k": int64(i)}})
	}
	some := &ScopeGraph{}
	props := func(i int) map[string]any {
		m := map[string]any{"i": int64(i)}
		for _, k := range []string{"k", "j"} {
			if r.IntN(3) > 0 {
				m[k] = 1 + r.Int64N(3)
			}
		}
		return m
	}
	const n = 4
	for i := range n {
		some.Nodes = append(some.Nodes, ScopeGraphNode{Label: pickOf(r, "A", "B"), Props: props(i)})
	}
	for i, ends := range [][2]int{{0, 0}, {1, 2}, {1, 2}, {r.IntN(n), r.IntN(n)}, {r.IntN(n), r.IntN(n)}} {
		some.Rels = append(some.Rels, ScopeGraphRel{Src: ends[0], Dst: ends[1], Type: pickOf(r, "R", "S"), Props: props(i)})
	}
	return []*ScopeGraph{two, ring, some, ScopeMultigraph()}
}

// ScopeMultigraph returns five nodes with two self-loops, relationships in parallel
// both ways, and a node without any.
func ScopeMultigraph() *ScopeGraph {
	g := &ScopeGraph{}
	for i, label := range []string{"A", "B", "A", "A:B", "B"} {
		p := map[string]any{"i": int64(i), "k": int64(i%3 + 1)}
		if i%2 == 0 {
			p["j"] = int64(2)
		}
		g.Nodes = append(g.Nodes, ScopeGraphNode{Label: label, Props: p})
	}
	for i, r := range []ScopeGraphRel{{Src: 0, Dst: 0, Type: "R"}, {Src: 0, Dst: 1, Type: "R"}, {Src: 0, Dst: 1, Type: "R"}, {Src: 1, Dst: 0, Type: "S"}, {Src: 1, Dst: 2, Type: "S"}, {Src: 2, Dst: 2, Type: "S"}, {Src: 2, Dst: 3, Type: "R"}} {
		r.Props = map[string]any{"i": int64(i), "k": int64(i%2 + 1)}
		g.Rels = append(g.Rels, r)
	}
	return g
}

// ScopeStudyGraph returns four nodes and eight relationships, one of them a self-loop;
// w holds equal numbers of both types, neighbours of 2^53, and NaN.
func ScopeStudyGraph() *ScopeGraph {
	n := func(label string, props map[string]any) ScopeGraphNode {
		return ScopeGraphNode{Label: label, Props: props}
	}
	r := func(src, dst int, typ string, props map[string]any) ScopeGraphRel {
		return ScopeGraphRel{Src: src, Dst: dst, Type: typ, Props: props}
	}
	return &ScopeGraph{
		Nodes: []ScopeGraphNode{
			n("A", map[string]any{"i": int64(0), "k": int64(1)}), n("B", map[string]any{"i": int64(1), "k": int64(2)}),
			n("A", map[string]any{"i": int64(2)}), n("A", map[string]any{"i": int64(3), "k": int64(3)}),
		},
		Rels: []ScopeGraphRel{
			r(0, 1, "R", map[string]any{"i": int64(0), "w": int64(1), "j": int64(1)}),
			r(1, 0, "S", map[string]any{"i": int64(1), "w": int64(2), "j": int64(1)}),
			r(0, 0, "R", map[string]any{"i": int64(2), "w": 1.0, "j": int64(1)}),
			r(1, 2, "R", map[string]any{"i": int64(3), "j": int64(2)}),
			r(2, 3, "S", map[string]any{"i": int64(4), "w": int64(1<<53 + 1), "j": int64(2)}),
			r(3, 0, "R", map[string]any{"i": int64(5), "w": float64(1 << 53), "j": int64(2)}),
			r(0, 3, "S", map[string]any{"i": int64(6), "w": int64(3)}),
			r(2, 1, "S", map[string]any{"i": int64(7), "w": math.NaN()}),
		},
	}
}

// Judged reports whether the evaluator gives q an answer over g, or an error that
// the engine has to give too.
func (q *ScopeQuery) Judged(g *ScopeGraph) bool {
	_, err := q.Eval(g)
	return err == nil || errors.Is(err, errScopeFails)
}
