package cyphergen

import (
	"slices"
	"strings"
)

// scope_family.go — names the shape of a reduced failure, so that a battery can
// set apart the defects it knows. A family is decided by the statement alone,
// never by the kind of the disagreement.

type scopeFamily struct {
	name string
	has  func(q *ScopeQuery, shapes map[string]bool) bool
}

func shape(names ...string) func(*ScopeQuery, map[string]bool) bool {
	return func(_ *ScopeQuery, shapes map[string]bool) bool {
		return slices.ContainsFunc(names, func(n string) bool { return shapes[n] })
	}
}

// inProjections reports whether f holds for a projection of the statement, given
// the clause before it.
func inProjections(f func(before scopeClause, p *cProj) bool) func(*ScopeQuery, map[string]bool) bool {
	var in func(cs []scopeClause) bool
	in = func(cs []scopeClause) bool {
		var before scopeClause
		for _, c := range cs {
			switch c := c.(type) {
			case *cProj:
				if f(before, c) {
					return true
				}
			case *cCall:
				if in(c.body) {
					return true
				}
			}
			before = c
		}
		return false
	}
	return func(q *ScopeQuery, _ map[string]bool) bool { return in(q.clauses) }
}

// unnamed reports a path with an element that has no variable.
func (p *scopePath) unnamed() bool {
	return slices.ContainsFunc(p.nodes, func(n *scopeNode) bool { return n.v == "" }) ||
		slices.ContainsFunc(p.rels, func(r *scopeRel) bool { return r.v == "" })
}

func adjacentUpdates(q *ScopeQuery, _ map[string]bool) bool {
	for i := 1; i < len(q.clauses); i++ {
		if isUpdate(q.clauses[i-1]) && isUpdate(q.clauses[i]) {
			return true
		}
	}
	return false
}

func (p *cProj) aggregates() bool {
	return slices.ContainsFunc(p.items, func(it scopeItem) bool { _, ok := it.x.(*xAgg); return ok })
}

// names returns every variable x mentions, in patterns and subqueries too.
func names(x scopeExpr) []string {
	var out []string
	var clauses func(cs []scopeClause)
	path := func(p *scopePath) {
		out = append(out, pathNames(p)...)
		for _, n := range p.nodes {
			for _, pr := range n.props {
				out = append(out, names(pr.x)...)
			}
		}
		for _, r := range p.rels {
			for _, pr := range r.props {
				out = append(out, names(pr.x)...)
			}
		}
	}
	clauses = func(cs []scopeClause) {
		for _, c := range cs {
			if m, ok := c.(*cMatch); ok {
				for _, p := range m.paths {
					path(p)
				}
				out = append(out, names(m.where)...)
			}
		}
	}
	walkExpr(x, func(x scopeExpr) {
		switch x := x.(type) {
		case xVar:
			out = append(out, string(x))
		case xProp:
			out = append(out, x.v)
		case xLabel:
			out = append(out, x.v)
		case *xPatComp:
			path(x.path)
		case *xPattern:
			path(x.path)
		case *xSub:
			clauses(x.body)
		}
	})
	return out
}

// anyExpr reports whether f holds for an expression of the statement, at any
// depth.
func anyExpr(q *ScopeQuery, f func(scopeExpr) bool) bool {
	found := false
	var clauses func(cs []scopeClause)
	visit := func(x scopeExpr) {
		walkExpr(x, func(x scopeExpr) {
			found = found || f(x)
			if s, ok := x.(*xSub); ok {
				clauses(s.body)
			}
		})
	}
	clauses = func(cs []scopeClause) {
		for _, c := range cs {
			switch c := c.(type) {
			case *cMatch:
				visit(c.where)
			case *cUnwind:
				visit(c.x)
			case *cCall:
				clauses(c.body)
			case *cForeach:
				visit(c.list)
			case *cProj:
				for _, it := range c.items {
					visit(it.x)
				}
				for _, s := range c.order {
					visit(s.x)
				}
				visit(c.where)
			}
		}
	}
	clauses(q.clauses)
	return found
}

var scopeFamilies = []scopeFamily{
	{"entity-returned-in-container-after-write", func(q *ScopeQuery, _ map[string]bool) bool { return q.returnsCarried() }},
	{"carried-entity-after-write", func(q *ScopeQuery, _ map[string]bool) bool {
		i := slices.IndexFunc(q.clauses, isUpdate)
		return i > 0 && slices.ContainsFunc(q.clauses[:i], func(c scopeClause) bool { _, ok := c.(*cProj); return ok })
	}},
	{"adjacent-updates", adjacentUpdates},
	{"merge-unnamed-path-after-relationship", func(q *ScopeQuery, _ map[string]bool) bool {
		for i, c := range q.clauses {
			if m, ok := c.(*cMerge); ok && m.path.v != "" && len(m.path.rels) > 0 && m.path.unnamed() {
				var b scopeWriter
				writeClauses(&b, q.clauses[:i])
				if strings.Contains(b.String(), "-[") {
					return true
				}
			}
		}
		return false
	}},
	{"call-rebinds-after-write", func(q *ScopeQuery, shapes map[string]bool) bool {
		return shapes["call-reuses-name"] && slices.ContainsFunc(q.clauses, isUpdate)
	}},
	// The body of a CALL writes, and binds a name that the outer query has and the
	// body does not import.
	{"call-writes-reused-name", shape("call-writes-reused-name")},
	{"merge-relationship-map-null", shape("merge-relationship-map-null")},
	{"bound-varlen-after-row-read", func(_ *ScopeQuery, shapes map[string]bool) bool {
		return shapes["bound-varlen"] && shapes["props-read-variable"]
	}},
	{"foreach-merge-and-write", shape("foreach-merge-and-write")},
	{"foreach-deletes-shadowed", shape("foreach-deletes-shadowed")},
	{"merge-node-copies-relationship", shape("merge-node-copies-relationship")},
	{"adjacent-updates-of-retyped-name", func(q *ScopeQuery, shapes map[string]bool) bool {
		return shapes["alias-changes-type"] && adjacentUpdates(q, shapes)
	}},
	{"bound-varlen", shape("bound-varlen")},
	{"merge-path-of-unnamed", func(q *ScopeQuery, _ map[string]bool) bool {
		return slices.ContainsFunc(q.clauses, func(c scopeClause) bool {
			m, ok := c.(*cMerge)
			return ok && m.path.v != "" && m.path.unnamed()
		})
	}},
	{"unnamed-merge-then-pattern", func(q *ScopeQuery, shapes map[string]bool) bool {
		return (shapes["pattern-comprehension"] || shapes["exists-subquery"] || shapes["count-subquery"] || shapes["pattern-predicate"]) && slices.ContainsFunc(q.clauses, func(c scopeClause) bool {
			m, ok := c.(*cMerge)
			return ok && m.path.unnamed()
		})
	}},
	{"number-as-entity", shape("number-as-entity")},
	{"undefined-in-foreach-list", shape("undefined-in-foreach-list")},
	{"mixed-path", shape("mixed-path")},
	{"props-read-later", shape("props-read-later")},
	{"bound-rel-in-subquery", shape("bound-rel@subquery")},
	{"bound-rel-undirected", matchesBoundRelBothWays},
	{"comprehension-of-bound-rel", comprehensionOfBoundRel},
	{"comprehension-path", func(q *ScopeQuery, _ map[string]bool) bool {
		return anyExpr(q, func(x scopeExpr) bool { c, ok := x.(*xPatComp); return ok && c.path.v != "" })
	}},
	{"foreach-list-reads-shadowed", func(q *ScopeQuery, _ map[string]bool) bool {
		return slices.ContainsFunc(q.clauses, func(c scopeClause) bool {
			f, ok := c.(*cForeach)
			return ok && slices.Contains(names(f.list), f.v)
		})
	}},
	{"unnamed-element-reads-variable", unnamedReads},
	{"order-by-binds", inProjections(func(_ scopeClause, p *cProj) bool {
		return (p.distinct || p.aggregates()) && slices.ContainsFunc(p.order, func(s scopeSort) bool {
			binds := false
			walkExpr(s.x, func(x scopeExpr) {
				switch x.(type) {
				case *xSub, *xPatComp:
					binds = true
				}
			})
			return binds
		})
	})},
	// ORDER BY uses a variable, inside an expression, that the projection renames.
	{"order-by-renamed", inProjections(func(_ scopeClause, p *cProj) bool {
		return slices.ContainsFunc(p.order, func(s scopeSort) bool {
			if _, bare := s.x.(xVar); bare {
				return false
			}
			return slices.ContainsFunc(p.items, func(it scopeItem) bool {
				v, ok := it.x.(xVar)
				return ok && string(v) != it.alias && slices.Contains(names(s.x), string(v))
			})
		})
	})},
	// An alias replaces the name of a grouping key of the aggregation before.
	{"alias-replaces-grouping-key", aliasReplacesKey},
	// An item names, for itself, what a sibling uses as its alias.
	{"alias-named-in-sibling", inProjections(func(_ scopeClause, p *cProj) bool {
		for i, it := range p.items {
			for j, other := range p.items {
				if v, bare := other.x.(xVar); i != j && (!bare || string(v) != other.alias) && slices.Contains(names(it.x), other.alias) {
					return true
				}
			}
		}
		return false
	})},
	{"renamed-node-grouping-key", inProjections(func(_ scopeClause, p *cProj) bool {
		return p.ret && p.aggregates() && slices.ContainsFunc(p.items, func(it scopeItem) bool {
			v, ok := it.x.(xVar)
			return ok && string(v) != it.alias
		})
	})},
	{"inner-binds-dropped", shape("inner-binds-dropped")},
	{"foreach-shadows-path-or-relationship", shape("foreach-shadows-path-or-relationship")},
	{"subquery-beside-aggregate", inProjections(func(_ scopeClause, p *cProj) bool {
		return p.aggregates() && slices.ContainsFunc(p.items, func(it scopeItem) bool {
			sub := false
			walkExpr(it.x, func(x scopeExpr) { _, ok := x.(*xSub); sub = sub || ok })
			return sub
		})
	})},
	{"optional-where-subquery", func(q *ScopeQuery, shapes map[string]bool) bool {
		return shapes["bound-node"] && slices.ContainsFunc(q.clauses, func(c scopeClause) bool {
			m, ok := c.(*cMatch)
			sub := false
			if ok && m.optional {
				walkExpr(m.where, func(x scopeExpr) { _, s := x.(*xSub); sub = sub || s })
			}
			return sub
		})
	}},
	{"subquery-reads-unwound-entity", shape("subquery-reads-unwound-entity")},
	{"comprehension-alias-reused", shape("comprehension-alias-reused")},
	{"grouping-key-shadows", shape("grouping-key-shadows")},
	{"alias-replaces-unwound-entity", shape("alias-replaces-unwound-entity")},
	{"alias-changes-type", shape("alias-changes-type")},
	{"optional-path-of-bound-node", optionalPathOfNode},
}

// aliasReplacesKey reports an alias that has the name of a grouping key of an
// earlier projection.
func aliasReplacesKey(q *ScopeQuery, _ map[string]bool) bool {
	keys := map[string]bool{}
	for _, c := range q.clauses {
		p, ok := c.(*cProj)
		if !ok {
			continue
		}
		for _, it := range p.items {
			if v, bare := it.x.(xVar); keys[it.alias] && (!bare || string(v) != it.alias) {
				return true
			}
		}
		for _, it := range p.items {
			if _, agg := it.x.(*xAgg); p.aggregates() && !agg {
				keys[it.alias] = true
			}
		}
	}
	return false
}

// matchesBoundRelBothWays reports a MATCH that names a bound relationship in an
// undirected pattern.
func matchesBoundRelBothWays(q *ScopeQuery, _ map[string]bool) bool {
	bound := map[string]bool{}
	for _, c := range q.clauses {
		m, ok := c.(*cMatch)
		if !ok {
			continue
		}
		for _, p := range m.paths {
			for _, r := range p.rels {
				if r.dir == 0 && !r.varlen && bound[r.v] {
					return true
				}
			}
		}
		for _, p := range m.paths {
			for _, r := range p.rels {
				bound[r.v] = r.v != ""
			}
		}
	}
	return false
}

func unnamedReads(q *ScopeQuery, _ map[string]bool) bool {
	unnamed := func(p *scopePath) bool {
		reads := func(v string, ps []scopeProp) bool {
			return v == "" && slices.ContainsFunc(ps, func(p scopeProp) bool { return len(varsOf(p.x)) > 0 })
		}
		return slices.ContainsFunc(p.nodes, func(n *scopeNode) bool { return reads(n.v, n.props) }) ||
			slices.ContainsFunc(p.rels, func(r *scopeRel) bool { return reads(r.v, r.props) })
	}
	var in func(cs []scopeClause) bool
	in = func(cs []scopeClause) bool {
		return slices.ContainsFunc(cs, func(c scopeClause) bool {
			switch c := c.(type) {
			case *cMatch:
				return slices.ContainsFunc(c.paths, unnamed)
			case *cCall:
				return in(c.body)
			}
			return false
		})
	}
	return in(q.clauses) || anyExpr(q, func(x scopeExpr) bool {
		switch x := x.(type) {
		case *xPatComp:
			return unnamed(x.path)
		case *xPattern:
			return unnamed(x.path)
		case *xSub:
			return in(x.body)
		}
		return false
	})
}

// returnsCarried reports a statement that writes, and returns a path or a list of
// entities.
func (q *ScopeQuery) returnsCarried() bool {
	i := slices.IndexFunc(q.clauses, isUpdate)
	if i < 0 {
		return false
	}
	c := newScopeChecker()
	for _, t := range c.clauses(q.clauses, scopeVars{}) {
		if t == tyPath || t == tyNodes || t == tyRels {
			return true
		}
	}
	return false
}

func optionalPathOfNode(q *ScopeQuery, _ map[string]bool) bool {
	var in func(cs []scopeClause) bool
	in = func(cs []scopeClause) bool {
		return slices.ContainsFunc(cs, func(c scopeClause) bool {
			switch c := c.(type) {
			case *cMatch:
				return c.optional && slices.ContainsFunc(c.paths, func(p *scopePath) bool { return p.v != "" && len(p.rels) == 0 && p.nodes[0].v != "" })
			case *cCall:
				return in(c.body)
			}
			return false
		})
	}
	return in(q.clauses)
}

// comprehensionOfBoundRel reports a pattern comprehension or predicate that names a
// bound relationship in an undirected pattern.
func comprehensionOfBoundRel(q *ScopeQuery, shapes map[string]bool) bool {
	return shapes["bound-rel-undirected"] && anyExpr(q, func(x scopeExpr) bool {
		c, ok := x.(*xPatComp)
		return ok && slices.ContainsFunc(c.path.rels, func(r *scopeRel) bool { return r.v != "" && r.dir == 0 })
	})
}

// Families names the known shapes that a reduced failure has.
func (q *ScopeQuery) Families() []string {
	shapes, _, _ := q.check()
	var out []string
	for _, f := range scopeFamilies {
		if f.has(q, shapes) {
			out = append(out, f.name)
		}
	}
	return out
}

// Neo4jDiffers names the reason for which Neo4j 5 answers the statement otherwise
// than openCypher 9, or "".
func (q *ScopeQuery) Neo4jDiffers() string {
	paths := map[string]bool{}
	var collect func(cs []scopeClause)
	collect = func(cs []scopeClause) {
		for _, c := range cs {
			switch c := c.(type) {
			case *cMatch:
				for _, p := range c.paths {
					paths[p.v] = p.v != ""
				}
			case *cCall:
				collect(c.body)
			}
		}
	}
	collect(q.clauses)
	reads := func(x scopeExpr) bool {
		return x != nil && slices.ContainsFunc(names(x), func(n string) bool { return paths[n] })
	}
	if inProjections(func(_ scopeClause, p *cProj) bool {
		return (p.distinct || p.aggregates()) && (reads(p.where) || slices.ContainsFunc(p.order, func(s scopeSort) bool { return reads(s.x) }))
	})(q, nil) {
		return "refuses a path after DISTINCT or an aggregation"
	}
	shapes, _, _ := q.check()
	if (shapes["delete"] || shapes["delete@subquery"]) && (shapes["set-label"] || shapes["remove-label"] || shapes["set-from-entity"] ||
		shapes["set-label@subquery"] || shapes["remove-label@subquery"] || shapes["set-from-entity@subquery"]) {
		return "fails on a label write to a deleted node and copies from a deleted entity"
	}
	if shapes["list-comprehension-shadows@subquery"] || shapes["quantifier-shadows@subquery"] {
		return "refuses a list variable that shadows an outer name inside a subquery"
	}
	if optionalPathOfNode(q, shapes) {
		return "keeps the path of a bound node when the rest of an OPTIONAL MATCH fails"
	}
	return ""
}
