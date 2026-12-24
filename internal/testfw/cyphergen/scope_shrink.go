package cyphergen

import "slices"

// scope_shrink.go — reduces a failing statement. Every reduction copies what it
// changes, so the statements share the rest.

// Shrink returns the smallest statement it reaches from q, one reduction at a time,
// for which fails still holds, calling fails at most limit times.
func (q *ScopeQuery) Shrink(limit int, fails func(*ScopeQuery) bool) *ScopeQuery {
	for {
		smaller := (*ScopeQuery)(nil)
		for _, c := range q.reductions() {
			if len(c.String()) >= len(q.String()) {
				continue
			}
			_, was, _ := q.check()
			if _, undefined, ok := c.check(); !ok || undefined != was {
				continue
			}
			limit--
			if limit < 0 {
				return q
			}
			if fails(c) {
				smaller = c
				break
			}
		}
		if smaller == nil {
			return q
		}
		q = smaller
	}
}

// reduceSlice returns xs without one element, and with one element reduced.
func reduceSlice[T any](xs []T, reduce func(T) []T) [][]T {
	var out [][]T
	for i := range xs {
		out = append(out, slices.Delete(slices.Clone(xs), i, i+1))
	}
	for i, x := range xs {
		for _, y := range reduce(x) {
			c := slices.Clone(xs)
			c[i] = y
			out = append(out, c)
		}
	}
	return out
}

// with returns a copy of x changed by f.
func with[T any](x *T, f func(*T)) *T {
	c := *x
	f(&c)
	return &c
}

func none[T any](T) []T { return nil }

// reduceOpt reduces an optional expression, first to nothing.
func reduceOpt(x scopeExpr) []scopeExpr {
	if x == nil {
		return nil
	}
	return append([]scopeExpr{nil}, reduceExpr(x)...)
}

func reduceClause(c scopeClause) []scopeClause {
	if out := reduceUpdate(c); out != nil {
		return out
	}
	var out []scopeClause
	switch c := c.(type) {
	case *cMatch:
		if c.optional {
			out = append(out, with(c, func(c *cMatch) { c.optional = false }))
		}
		for _, w := range reduceOpt(c.where) {
			out = append(out, with(c, func(c *cMatch) { c.where = w }))
		}
		for _, ps := range reduceSlice(c.paths, reducePath) {
			if len(ps) > 0 {
				out = append(out, with(c, func(c *cMatch) { c.paths = ps }))
			}
		}
	case *cProj:
		if c.ret && (len(c.items) != 1 || c.star || exprText(c.items[0].x) != "count(*)") {
			out = append(out, &cProj{ret: true, items: []scopeItem{{x: &xAgg{name: "count"}, alias: "n"}}, skip: -1, limit: -1})
		}
		if c.distinct {
			out = append(out, with(c, func(c *cProj) { c.distinct = false }))
		}
		if c.star {
			out = append(out, with(c, func(c *cProj) { c.star = false }))
		}
		for _, w := range reduceOpt(c.where) {
			out = append(out, with(c, func(c *cProj) { c.where = w }))
		}
		if c.limit >= 0 {
			out = append(out, with(c, func(c *cProj) { c.limit = -1 }))
		}
		if c.skip >= 0 {
			out = append(out, with(c, func(c *cProj) { c.skip = -1 }))
		}
		for _, o := range reduceSlice(c.order, func(s scopeSort) []scopeSort {
			var out []scopeSort
			if s.desc {
				out = append(out, scopeSort{x: s.x})
			}
			for _, x := range reduceExpr(s.x) {
				out = append(out, scopeSort{x: x, desc: s.desc})
			}
			return out
		}) {
			out = append(out, with(c, func(c *cProj) { c.order = o }))
		}
		for _, items := range reduceSlice(c.items, func(it scopeItem) []scopeItem {
			var out []scopeItem
			for _, x := range reduceExpr(it.x) {
				out = append(out, scopeItem{x: x, alias: it.alias})
			}
			return out
		}) {
			out = append(out, with(c, func(c *cProj) { c.items = items }))
		}
	case *cUnwind:
		for _, x := range reduceExpr(c.x) {
			out = append(out, &cUnwind{x: x, v: c.v})
		}
	case *cCall:
		for _, im := range reduceSlice(c.imports, none[string]) {
			out = append(out, with(c, func(c *cCall) { c.imports = im }))
		}
		for _, b := range reduceSlice(c.body, reduceClause) {
			if len(b) > 0 {
				out = append(out, with(c, func(c *cCall) { c.body = b }))
			}
		}
	case *cForeach:
		for _, x := range reduceExpr(c.list) {
			out = append(out, with(c, func(c *cForeach) { c.list = x }))
		}
		for _, b := range reduceSets(c.body) {
			if len(b) > 0 {
				out = append(out, with(c, func(c *cForeach) { c.body = b }))
			}
		}
	}
	return out
}

func reducePath(p *scopePath) []*scopePath {
	var out []*scopePath
	if n := len(p.nodes); n > 1 {
		out = append(out,
			&scopePath{v: p.v, nodes: p.nodes[:n-1], rels: p.rels[:n-2]},
			&scopePath{v: p.v, nodes: p.nodes[1:], rels: p.rels[1:]})
	}
	if p.v != "" {
		out = append(out, with(p, func(p *scopePath) { p.v = "" }))
	}
	for i, n := range p.nodes {
		for _, m := range reduceNode(n) {
			out = append(out, with(p, func(p *scopePath) {
				p.nodes = slices.Clone(p.nodes)
				p.nodes[i] = m
			}))
		}
	}
	for i, r := range p.rels {
		for _, m := range reduceRel(r) {
			out = append(out, with(p, func(p *scopePath) {
				p.rels = slices.Clone(p.rels)
				p.rels[i] = m
			}))
		}
	}
	return out
}

func reduceProps(ps []scopeProp) [][]scopeProp {
	return reduceSlice(ps, func(p scopeProp) []scopeProp {
		xs := reduceExpr(p.x)
		out := make([]scopeProp, len(xs))
		for i, x := range xs {
			out[i] = scopeProp{key: p.key, x: x}
		}
		return out
	})
}

func reduceNode(n *scopeNode) []*scopeNode {
	var out []*scopeNode
	if n.v != "" {
		out = append(out, with(n, func(n *scopeNode) { n.v = "" }))
	}
	if n.label != "" {
		out = append(out, with(n, func(n *scopeNode) { n.label = "" }))
	}
	for _, ps := range reduceProps(n.props) {
		out = append(out, with(n, func(n *scopeNode) { n.props = ps }))
	}
	return out
}

func reduceRel(r *scopeRel) []*scopeRel {
	var out []*scopeRel
	if r.v != "" {
		out = append(out, with(r, func(r *scopeRel) { r.v = "" }))
	}
	if r.typ != "" {
		out = append(out, with(r, func(r *scopeRel) { r.typ = "" }))
	}
	if r.varlen && r.lo >= 0 {
		out = append(out, with(r, func(r *scopeRel) { r.varlen = false }))
	}
	if r.dir != 0 {
		out = append(out, with(r, func(r *scopeRel) { r.dir = 0 }))
	}
	for _, ps := range reduceProps(r.props) {
		out = append(out, with(r, func(r *scopeRel) { r.props = ps }))
	}
	return out
}

// reduceExpr returns simpler expressions; the checker drops those of another
// type.
func reduceExpr(x scopeExpr) []scopeExpr {
	var out []scopeExpr
	switch x := x.(type) {
	case xInt:
		return nil
	case *xNeg:
		out = append(out, x.x)
		for _, y := range reduceExpr(x.x) {
			out = append(out, &xNeg{x: y})
		}
	case *xBin:
		out = append(out, x.l, x.r)
		for _, l := range reduceExpr(x.l) {
			out = append(out, &xBin{op: x.op, l: l, r: x.r})
		}
		for _, r := range reduceExpr(x.r) {
			out = append(out, &xBin{op: x.op, l: x.l, r: r})
		}
	case *xNot:
		out = append(out, x.x)
		for _, y := range reduceExpr(x.x) {
			out = append(out, &xNot{x: y})
		}
	case *xIsNull:
		for _, y := range reduceExpr(x.x) {
			out = append(out, &xIsNull{x: y, not: x.not})
		}
	case *xFn:
		out = append(out, x.args...)
		for _, args := range reduceSlice(x.args, reduceExpr) {
			out = append(out, &xFn{name: x.name, args: args})
		}
	case xList:
		for _, xs := range reduceSlice([]scopeExpr(x), reduceExpr) {
			out = append(out, xList(xs))
		}
	case *xComp:
		out = append(out, x.src)
		for _, w := range reduceOpt(x.where) {
			out = append(out, with(x, func(x *xComp) { x.where = w }))
		}
		for _, y := range reduceExpr(x.src) {
			out = append(out, with(x, func(x *xComp) { x.src = y }))
		}
		for _, y := range reduceExpr(x.out) {
			out = append(out, with(x, func(x *xComp) { x.out = y }))
		}
	case *xQuant:
		for _, y := range reduceExpr(x.src) {
			out = append(out, with(x, func(x *xQuant) { x.src = y }))
		}
		for _, y := range reduceExpr(x.where) {
			out = append(out, with(x, func(x *xQuant) { x.where = y }))
		}
	case *xPatComp:
		for _, w := range reduceOpt(x.where) {
			out = append(out, with(x, func(x *xPatComp) { x.where = w }))
		}
		for _, p := range reducePath(x.path) {
			out = append(out, with(x, func(x *xPatComp) { x.path = p }))
		}
		for _, y := range reduceExpr(x.out) {
			out = append(out, with(x, func(x *xPatComp) { x.out = y }))
		}
	case *xPattern:
		for _, p := range reducePath(x.path) {
			out = append(out, &xPattern{path: p})
		}
	case *xSub:
		for _, b := range reduceSlice(x.body, reduceClause) {
			out = append(out, &xSub{kind: x.kind, body: b})
		}
	case *xAgg:
		if x.arg != nil {
			out = append(out, &xAgg{name: "count"})
			for _, y := range reduceExpr(x.arg) {
				out = append(out, with(x, func(x *xAgg) { x.arg = y }))
			}
		}
	}
	return append(out, xInt(1))
}
