package cyphergen

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// scope_check.go — the static rules of the scope profile: which variables a
// clause sees (openCypher 9, "Variables", "WITH" and "ORDER BY"; TCK WithWhere7,
// WithOrderBy4), and the shapes a statement holds, for the coverage table.

// errScopeIll marks a statement outside the profile: the generator and the
// shrinker drop it.
var errScopeIll = errors.New("cyphergen: outside the scope profile")

type scopeType uint8

const (
	tyAny scopeType = iota
	tyNode
	tyRel
	tyPath
	tyInt
	tyBool
	tyString
	tyNodes
	tyRels
	tyInts
	tyLists
	tyVal  // a value of any kind but a node, a relationship or a path; see scope_typed.go
	tyVals // a list of them
)

var listOf = map[scopeType]scopeType{tyNode: tyNodes, tyRel: tyRels, tyInt: tyInts, tyInts: tyLists, tyVal: tyVals, tyString: tyVals}

var elemOf = map[scopeType]scopeType{tyNodes: tyNode, tyRels: tyRel, tyInts: tyInt, tyLists: tyInts, tyVals: tyVal}

type scopeVars map[string]scopeType

type scopeChecker struct {
	undefined  bool
	ill        bool
	shapes     map[string]bool
	inner      int             // the depth of EXISTS, COUNT and CALL bodies
	nullable   map[string]bool // bound by an OPTIONAL MATCH
	ever       scopeVars       // every name the statement has bound, with its last type
	unwound    map[string]bool // entities bound by UNWIND
	compAlias  map[string]bool // aliases of items that hold a pattern comprehension
	gone       map[string]bool // variables that a DELETE names; they stay in scope
	typedNames []string        // the variables that expressions able to fail read, in the condition being checked
	unit       bool            // the clauses to check next are the body of a CALL without RETURN
	keep       scopeVars       // in a subquery, the outer variables, which a WITH leaves in scope
}

func newScopeChecker() *scopeChecker {
	return &scopeChecker{shapes: map[string]bool{}, nullable: map[string]bool{}, ever: scopeVars{}, unwound: map[string]bool{}, compAlias: map[string]bool{}, gone: map[string]bool{}}
}

func (c *scopeChecker) bad() scopeType {
	c.ill = true
	return tyAny
}

// tag records a shape, and that a subquery holds it.
func (c *scopeChecker) tag(s string) {
	c.shapes[s] = true
	if c.inner > 0 {
		c.shapes[s+"@subquery"] = true
	}
}

// check analyses the statement. ok is false outside the profile; undefined
// reports a reference to a variable that is not in scope, which openCypher
// refuses.
func (q *ScopeQuery) check() (shapes map[string]bool, undefined, ok bool) {
	c := newScopeChecker()
	if len(q.clauses) == 0 {
		return nil, false, false
	}
	if p, isProj := q.clauses[len(q.clauses)-1].(*cProj); !isProj || !p.ret {
		return nil, false, false
	}
	c.clauses(q.clauses, scopeVars{})
	if len(q.union) > 0 && !c.ill {
		c.checkUnion(q)
	}
	return c.shapes, c.undefined, !c.ill
}

// Shapes returns the scope and binding shapes the statement holds.
func (q *ScopeQuery) Shapes() []string {
	shapes, undefined, _ := q.check()
	if undefined {
		shapes["undefined-variable"] = true
	}
	return slices.Sorted(maps.Keys(shapes))
}

// Skeleton names the clauses and the shapes of the statement: reduced failures
// with one skeleton most likely have one cause.
func (q *ScopeQuery) Skeleton() string {
	parts := make([]string, 0, len(q.clauses)+1)
	for _, c := range q.clauses {
		switch c := c.(type) {
		case *cMatch:
			name := "MATCH"
			if c.optional {
				name = "OPTIONAL"
			}
			if c.where != nil {
				name += "+WHERE"
			}
			parts = append(parts, name)
		case *cUnwind:
			parts = append(parts, "UNWIND")
		case *cCall:
			parts = append(parts, "CALL")
		case *cSet, *cSetMap, *cLabel:
			parts = append(parts, "SET")
		case *cCreate:
			parts = append(parts, "CREATE")
		case *cMerge:
			parts = append(parts, "MERGE")
		case *cRemove:
			parts = append(parts, "REMOVE")
		case *cDelete:
			parts = append(parts, "DELETE")
		case *cForeach:
			parts = append(parts, "FOREACH")
		case *cProj:
			name := "WITH"
			if c.ret {
				name = "RETURN"
			}
			for _, f := range []struct {
				has  bool
				name string
			}{
				{c.distinct, "+DISTINCT"},
				{slices.ContainsFunc(c.items, func(it scopeItem) bool { _, ok := it.x.(*xAgg); return ok }), "+AGG"},
				{len(c.order) > 0, "+ORDER"},
				{c.limit >= 0 || c.skip >= 0, "+LIMIT"},
				{c.where != nil, "+WHERE"},
			} {
				if f.has {
					name += f.name
				}
			}
			parts = append(parts, name)
		}
	}
	if len(q.union) > 0 {
		parts = append(parts, "UNION")
	}
	return strings.Join(parts, " ") + " [" + strings.Join(q.Shapes(), ",") + "]"
}

// Undefined reports whether the statement names a variable that is not in scope,
// so that it must be refused.
func (q *ScopeQuery) Undefined() bool {
	_, undefined, _ := q.check()
	return undefined
}

func (c *scopeChecker) clauses(cs []scopeClause, in scopeVars) scopeVars {
	if i := slices.IndexFunc(cs, isUpdate); i >= 0 {
		var b scopeWriter
		writeClauses(&b, cs[i+1:])
		if strings.Contains(b.String(), ".w") {
			c.tag("reads-after-write")
			if strings.Contains(b.String(), "nodes(") || strings.Contains(b.String(), "relationships(") || strings.Contains(b.String(), " IN ") {
				c.tag("reads-carried-after-write")
			}
		}
	}
	vars := maps.Clone(in)
	dropped := map[string]bool{}
	optional, updated := false, false
	unit := c.unit
	c.unit = false
	var wrote []string // the kinds of updating clauses so far
	for i, cl := range cs {
		maps.Copy(c.ever, vars)
		if updated && !isUpdate(cl) {
			if _, ok := cl.(*cProj); !ok {
				c.bad()
			}
		}
		updated = writesGraph(cl)
		if _, reads := cl.(*cMatch); reads {
			for _, kind := range wrote {
				c.tag("match-after-" + kind)
			}
		}
		switch cl := cl.(type) {
		case *cMatch:
			before := vars
			vars = c.matchClause(cl, vars, dropped, optional)
			c.typedNames = nil
			c.predicate(cl.where, vars, vars)
			for _, v := range c.typedNames {
				if _, had := before[v]; !had {
					c.bad() // an engine may read it for a candidate that does not match
				}
			}
			optional = optional || cl.optional
		case *cUnwind:
			t := c.expr(cl.x, vars)
			if _, had := vars[cl.v]; had || elemOf[t] == tyAny {
				c.bad()
			}
			vars[cl.v] = elemOf[t]
			if vars[cl.v] == tyNode || vars[cl.v] == tyRel {
				c.unwound[cl.v] = true
			}
		case *cProj:
			if cl.ret != (i == len(cs)-1) {
				c.bad()
			}
			next := c.projection(cl, vars)
			if c.keep != nil && !cl.ret {
				c.tag("with-in-subquery")
				for v, t := range next {
					if _, outer := c.keep[v]; outer && !cl.star && (t != c.keep[v] || !slices.ContainsFunc(cl.items, func(it scopeItem) bool { return it.alias == v && it.x == scopeExpr(xVar(v)) })) {
						c.bad() // openCypher does not say what an alias of an outer name does
					}
				}
				// Whether the outer variables group an aggregation, so that no row gives no
				// row, is open: openCypher has no such subquery and Neo4j says yes.
				if cl.aggregates() || len(cl.order) > 0 || cl.where != nil && (cl.distinct || cl.aggregates()) {
					c.bad()
				}
				maps.Copy(next, c.keep)
			}
			if c.inner == 0 {
				c.gone = map[string]bool{}
			}
			for v := range vars {
				if _, kept := next[v]; !kept {
					dropped[v] = true
					optional = false
				}
			}
			vars = next
		case *cCall:
			c.callClause(cl, vars)
		case *cCreate, *cMerge, *cSet, *cRemove, *cDelete, *cSetMap, *cLabel:
			vars = c.updating(cl, vars)
			wrote = append(wrote, c.wrote(cl))
			if len(wrote) > 2 {
				c.tag("three-updates")
			}
		case *cForeach:
			c.foreachClause(cl, vars)
		}
	}
	if updated && !unit {
		c.bad()
	}
	return vars
}

// callClause checks CALL { } and adds the columns it returns to vars.
func (c *scopeChecker) callClause(cl *cCall, vars scopeVars) {
	inner := scopeVars{}
	for _, v := range cl.imports {
		t, ok := vars[v]
		if !ok {
			c.bad()
		}
		inner[v] = t
	}
	c.inner++
	keep := c.keep
	if len(cl.body) == 0 {
		c.bad()
		return
	}
	c.keep = nil
	c.unit = isUpdate(cl.body[len(cl.body)-1])
	unit := c.unit
	out := c.clauses(cl.body, inner)
	c.keep = keep
	if slices.ContainsFunc(cl.body, writesGraph) {
		c.tag("call-writes")
	}
	c.inner--
	for _, v := range clauseBindings(cl.body) {
		if _, outer := vars[v]; outer && !slices.Contains(cl.imports, v) {
			c.tag("call-reuses-name")
			if slices.ContainsFunc(cl.body, isUpdate) {
				c.tag("call-writes-reused-name")
			}
		}
	}
	c.tag("call-subquery")
	if unit {
		c.tag("call-unit")
		return
	}
	if p, ok := cl.body[len(cl.body)-1].(*cProj); !ok || !p.ret || p.star {
		c.bad()
	}
	for v, t := range out {
		if _, had := vars[v]; had {
			c.bad()
		}
		vars[v] = t
	}
}

func (c *scopeChecker) foreachClause(cl *cForeach, vars scopeVars) {
	was := c.undefined
	t := elemOf[c.expr(cl.list, vars)]
	if c.undefined && !was {
		c.tag("undefined-in-foreach-list")
	}
	if t == tyAny || len(cl.body) == 0 {
		c.bad()
	}
	inner := maps.Clone(vars)
	if _, shadows := inner[cl.v]; shadows {
		c.tag("foreach-shadows")
		if inner[cl.v] == tyPath || inner[cl.v] == tyRel {
			c.tag("foreach-shadows-path-or-relationship")
		}
	}
	inner[cl.v] = t
	gone := maps.Clone(c.gone)
	for _, u := range cl.body {
		if _, nested := u.(*cForeach); nested || !isUpdate(u) {
			c.bad()
		}
		inner = c.updating(u, inner)
		switch u := u.(type) {
		case *cCreate:
			c.tag("foreach-create")
		case *cMerge:
			c.tag("foreach-merge")
			if len(cl.body) > 1 {
				c.tag("foreach-merge-and-write")
			}
		case *cDelete:
			if u.v == cl.v && slices.Contains(names(cl.list), cl.v) {
				c.tag("foreach-deletes-shadowed")
			}
		}
	}
	c.gone = gone
	c.tag("foreach")
}

// matchClause checks the pattern of a MATCH and returns vars with the variables it
// binds.
func (c *scopeChecker) matchClause(cl *cMatch, vars scopeVars, dropped map[string]bool, optional bool) scopeVars {
	before := maps.Clone(vars)
	vars = c.pattern(cl.paths, vars, false)
	for v := range vars {
		if _, had := before[v]; !had {
			if dropped[v] {
				c.tag("rebind-dropped")
				if optional {
					c.tag("rebind-dropped-after-optional")
				}
				delete(dropped, v)
			}
			delete(c.nullable, v)
			if cl.optional {
				c.nullable[v] = true
			}
		}
	}
	return vars
}

func (c *scopeChecker) set(s *cSet, vars scopeVars) {
	t := c.expr(xVar(s.v), vars)
	if t != tyNode && t != tyRel || !slices.Contains([]string{"k", "j", "w"}, s.key) || c.expr(s.x, vars) != tyInt || strings.Contains(exprText(s.x), "."+s.key) {
		c.bad()
	}
}

func (c *scopeChecker) wrote(cl scopeClause) string {
	return strings.ToLower(strings.TrimPrefix(fmt.Sprintf("%T", cl), "*cyphergen.c"))
}

// clauseBindings returns the pattern variables cs binds.
func clauseBindings(cs []scopeClause) []string {
	var out []string
	for _, cl := range cs {
		var paths []*scopePath
		switch cl := cl.(type) {
		case *cMatch:
			paths = cl.paths
		case *cCreate:
			paths = cl.paths
		case *cMerge:
			paths = []*scopePath{cl.path}
		}
		for _, p := range paths {
			out = append(out, pathNames(p)...)
		}
	}
	return out
}

func pathNames(p *scopePath) []string {
	out := make([]string, 0, 1+len(p.nodes)+len(p.rels))
	out = append(out, p.v)
	for _, n := range p.nodes {
		out = append(out, n.v)
	}
	for _, r := range p.rels {
		out = append(out, r.v)
	}
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

// pattern checks the paths of one clause and returns vars with the variables
// they bind. With closed, they may bind none.
func (c *scopeChecker) pattern(paths []*scopePath, outer scopeVars, closed bool) scopeVars {
	vars := maps.Clone(outer)
	rels := map[string]bool{}
	bind := func(v string, t scopeType) {
		if v == "" {
			return
		}
		have, ok := vars[v]
		switch {
		case !ok && closed:
			c.bad()
		case !ok:
			vars[v] = t
		case have == tyInt && (t == tyNode || t == tyRel):
			c.tag("number-as-entity")
		case have != t:
			c.bad()
		default:
			if _, was := outer[v]; was && t == tyNode {
				c.tag("bound-node")
				if c.nullable[v] {
					c.tag("nullable-node-named")
				}
			}
		}
	}
	for _, p := range paths {
		fixed, varlen := 0, 0
		for _, n := range p.nodes {
			bind(n.v, tyNode)
		}
		for _, r := range p.rels {
			t := tyRel
			if r.varlen {
				t = tyRels
				varlen++
			} else {
				fixed++
			}
			if r.v != "" {
				if rels[r.v] {
					c.bad()
				}
				rels[r.v] = true
				_, was := outer[r.v]
				if r.varlen && was != (r.lo < 0) {
					c.bad()
				}
				if was && r.varlen {
					c.tag("bound-varlen")
				} else if was {
					c.tag("bound-rel")
					if !slices.ContainsFunc(p.nodes, func(n *scopeNode) bool { return n.v != "" }) {
						c.tag("bound-rel-between-unnamed-nodes")
					}
					if r.dir == 0 {
						c.tag("bound-rel-undirected")
					}
					if c.nullable[r.v] {
						c.tag("nullable-rel-named")
					}
				}
			}
			if r.varlen && r.lo < 0 && r.v == "" {
				c.bad()
			}
			bind(r.v, t)
		}
		if p.v != "" && varlen > 0 {
			c.tag("varlen-path")
			if fixed > 0 {
				c.tag("mixed-path")
			}
		}
	}
	// Property maps read every variable of the clause, a later one included.
	seen := maps.Clone(outer)
	readsOf := func(self string, ps []scopeProp) {
		for _, p := range ps {
			if c.expr(p.x, vars) != tyInt {
				c.bad()
			}
			for _, v := range varsOf(p.x) {
				if v == self {
					c.bad()
				}
				c.tag("props-read-variable")
				if _, ok := seen[v]; !ok {
					c.tag("props-read-later")
				}
			}
		}
	}
	for _, p := range paths {
		for i, n := range p.nodes {
			if i > 0 {
				r := p.rels[i-1]
				readsOf(r.v, r.props)
				seen[r.v] = tyRel
			}
			readsOf(n.v, n.props)
			seen[n.v] = tyNode
		}
	}
	for _, p := range paths {
		if p.v == "" {
			continue
		}
		if _, ok := vars[p.v]; ok || closed {
			c.bad()
		}
		vars[p.v] = tyPath
	}
	return vars
}

// varsOf returns the variables whose value or property x reads directly.
func varsOf(x scopeExpr) []string {
	switch x := x.(type) {
	case xVar:
		return []string{string(x)}
	case xProp:
		return []string{x.v}
	case *xBin:
		return append(varsOf(x.l), varsOf(x.r)...)
	case *xFn:
		var out []string
		for _, a := range x.args {
			out = append(out, varsOf(a)...)
		}
		return out
	}
	return nil
}

// predicate checks a WHERE over vars; after are the variables that survive the
// clause, to tag a subquery that reads one the clause drops.
func (c *scopeChecker) predicate(x scopeExpr, vars, after scopeVars) {
	if x == nil {
		return
	}
	if c.expr(x, vars) != tyBool {
		c.bad()
	}
	nullTest, identity := false, false
	walkExpr(x, func(x scopeExpr) {
		switch x := x.(type) {
		case *xIsNull:
			if _, ok := x.x.(xProp); ok {
				nullTest = true
			}
		case *xFn:
			identity = identity || x.name == "id"
		case *xBin:
			if l, ok := x.l.(xVar); ok && (vars[string(l)] == tyNode || vars[string(l)] == tyRel) {
				identity = true
			}
		case *xSub:
			for _, v := range clauseBindings(x.body) {
				_, seen := vars[v]
				if _, kept := after[v]; seen && !kept {
					c.tag("subquery-reads-dropped")
				}
			}
		}
	})
	if nullTest && identity {
		c.tag("null-test-beside-identity")
	}
}

// walkExpr calls f for x and its operands, not inside subquery bodies.
func walkExpr(x scopeExpr, f func(scopeExpr)) {
	if x == nil {
		return
	}
	f(x)
	switch x := x.(type) {
	case *xBin:
		walkExpr(x.l, f)
		walkExpr(x.r, f)
	case *xNot:
		walkExpr(x.x, f)
	case *xNeg:
		walkExpr(x.x, f)
	case *xIsNull:
		walkExpr(x.x, f)
	case *xFn:
		for _, a := range x.args {
			walkExpr(a, f)
		}
	case xList:
		for _, a := range x {
			walkExpr(a, f)
		}
	case *xComp:
		walkExpr(x.src, f)
		walkExpr(x.where, f)
		walkExpr(x.out, f)
	case *xQuant:
		walkExpr(x.src, f)
		walkExpr(x.where, f)
	case *xPatComp:
		walkExpr(x.where, f)
		walkExpr(x.out, f)
	case *xAgg:
		walkExpr(x.arg, f)
	}
}

func (c *scopeChecker) projection(p *cProj, vars scopeVars) scopeVars {
	next := scopeVars{}
	if p.star {
		if len(vars) == 0 {
			c.bad()
		}
		next = maps.Clone(vars)
		c.tag("star")
	}
	aggregates := false
	for _, it := range p.items {
		var t scopeType
		if a, ok := it.x.(*xAgg); ok {
			aggregates = true
			t = c.aggregate(a, vars)
		} else {
			t = c.expr(it.x, vars)
		}
		if _, dup := next[it.alias]; dup || it.alias == "" {
			c.bad()
		}
		if v, bare := it.x.(xVar); !bare || string(v) != it.alias {
			if _, had := vars[it.alias]; had {
				c.tag("alias-shadows")
			}
		}
		next[it.alias] = t
	}
	c.aliases(p, vars, next, aggregates)
	if len(next) == 0 {
		c.bad()
	}
	sees := next
	if !aggregates && !p.distinct {
		sees = maps.Clone(vars)
		maps.Copy(sees, next)
	}
	was := c.undefined
	for _, s := range p.order {
		if t := c.expr(s.x, sees); t != tyInt && t != tyBool && t != tyVal && !c.undefined {
			c.bad()
		}
		walkExpr(s.x, func(x scopeExpr) {
			if p.respells(x, vars) {
				// Is it the projected column, or the expression over the new
				// variable? openCypher 9 says "only the new variables are
				// available"; Neo4j and GoGraph read the column.
				c.bad()
			}
			if sub, ok := x.(*xSub); ok {
				c.tag("subquery-in-order-by")
				for _, v := range clauseBindings(sub.body) {
					if _, had := vars[v]; had && sees[v] == tyAny {
						c.tag("order-by-subquery-rebinds")
					}
				}
			}
		})
	}
	c.predicate(p.where, sees, next)
	if c.undefined && !was {
		// openCypher 9 does not say whether a projected expression may be
		// spelt again after an aggregation, so such a statement is left out.
		text := ""
		for _, s := range p.order {
			text += exprText(s.x) + "\n"
		}
		if p.where != nil {
			text += exprText(p.where)
		}
		for _, it := range p.items {
			if strings.Contains(text, exprText(it.x)) {
				c.bad()
			}
		}
		c.tag("undefined-after-projection")
	}
	if p.where != nil && p.ret {
		c.bad()
	}
	if p.where != nil && (p.limit >= 0 || p.skip >= 0) {
		c.tag("where-after-limit")
	}
	if (p.limit >= 0 || p.skip >= 0) && len(p.order) == 0 {
		c.bad()
	}
	return next
}

// aliases tags what the aliases of a projection replace, and the names that its
// comprehensions share.
func (c *scopeChecker) aliases(p *cProj, vars, next scopeVars, aggregates bool) {
	comps := map[string]int{}
	for _, it := range p.items {
		walkExpr(it.x, func(x scopeExpr) {
			if pc, ok := x.(*xPatComp); ok {
				bound := pathNames(pc.path)
				slices.Sort(bound)
				for _, v := range slices.Compact(bound) {
					if _, outer := vars[v]; !outer {
						comps[v]++
					}
				}
			}
		})
		holds := false
		walkExpr(it.x, func(x scopeExpr) { _, ok := x.(*xPatComp); holds = holds || ok })
		if holds && c.compAlias[it.alias] {
			c.tag("comprehension-alias-reused")
		}
		c.compAlias[it.alias] = c.compAlias[it.alias] || holds
		_, bare := it.x.(xVar)
		if _, had := vars[it.alias]; had && !bare && aggregates {
			c.tag("grouping-key-shadows")
		}
		if v, bare := it.x.(xVar); c.unwound[it.alias] && (!bare || string(v) != it.alias) {
			c.tag("alias-replaces-unwound-entity")
		}
		if was, had := c.ever[it.alias]; had && was != next[it.alias] {
			c.tag("alias-changes-type")
		}
	}
	for _, n := range comps {
		if n > 1 {
			c.tag("comprehensions-share-name")
		}
	}
}

// respells reports whether x is spelt like an item of p that reads a variable which
// an alias of p replaces.
func (p *cProj) respells(x scopeExpr, vars scopeVars) bool {
	replaced := func(v string) bool {
		_, had := vars[v]
		return had && slices.ContainsFunc(p.items, func(it scopeItem) bool { return it.alias == v && it.x != scopeExpr(xVar(v)) })
	}
	if _, bare := x.(xVar); bare {
		return false
	}
	return slices.ContainsFunc(p.items, func(it scopeItem) bool {
		return exprText(it.x) == exprText(x) && slices.ContainsFunc(names(x), replaced)
	})
}

func (c *scopeChecker) aggregate(a *xAgg, vars scopeVars) scopeType {
	if a.arg == nil {
		if a.name != "count" || a.distinct {
			c.bad()
		}
		return tyInt
	}
	t := c.expr(a.arg, vars)
	if typedAggregates[a.name] && (a.name != "sum" || t != tyInt || a.distinct) {
		return c.typedAggregate(a, t)
	}
	switch a.name {
	case "count":
		return tyInt
	case "sum", "min", "max":
		if t != tyInt || a.distinct {
			return c.bad()
		}
		return tyInt
	case "collect":
		if listOf[t] == tyAny || a.distinct {
			return c.bad()
		}
		return listOf[t]
	}
	return c.bad()
}

func (c *scopeChecker) expr(x scopeExpr, vars scopeVars) scopeType {
	switch x := x.(type) {
	case xInt:
		return tyInt
	case xNull:
		return tyAny
	case xVar:
		if c.gone[string(x)] {
			c.tag("reads-deleted")
		}
		t, ok := vars[string(x)]
		if !ok {
			c.undefined = true
		}
		return t
	case xProp:
		if c.gone[x.v] {
			c.tag("reads-deleted")
		}
		t, ok := vars[x.v]
		if !ok {
			c.undefined = true
			return tyInt
		}
		if t == tyVal {
			c.typedNames = append(c.typedNames, x.v)
			c.tag("typed-property")
			return tyVal
		}
		if t != tyNode && t != tyRel {
			return c.bad()
		}
		return tyInt
	case xLit:
		if _, ok := x.v.(string); ok {
			return tyString
		}
		return tyVal
	case *xNeg:
		if !typedOperand(c.expr(x.x, vars)) || constant(x.x) {
			return c.bad()
		}
		c.typedNames = append(c.typedNames, names(x.x)...)
		c.tag("typed-op")
		return tyVal
	case xLabel:
		if c.gone[x.v] {
			c.tag("reads-deleted")
		}
		if t, ok := vars[x.v]; !ok {
			c.undefined = true
		} else if t != tyNode {
			return c.bad()
		}
		return tyBool
	case *xBin:
		return c.binary(x, vars)
	case *xNot:
		if c.expr(x.x, vars) != tyBool {
			return c.bad()
		}
		return tyBool
	case *xIsNull:
		c.expr(x.x, vars)
		return tyBool
	case *xFn:
		return c.function(x, vars)
	case xList:
		return c.list(x, vars)
	case *xComp:
		t := elemOf[c.expr(x.src, vars)]
		if t == tyAny {
			return c.bad()
		}
		inner := maps.Clone(vars)
		if _, had := inner[x.v]; had {
			c.tag("list-comprehension-shadows")
		}
		inner[x.v] = t
		c.predicate(x.where, inner, inner)
		return c.element(x.out, inner)
	case *xQuant:
		t := elemOf[c.expr(x.src, vars)]
		if t == tyAny || x.where == nil {
			return c.bad()
		}
		c.tag("quantifier")
		inner := maps.Clone(vars)
		if _, had := inner[x.v]; had {
			c.tag("quantifier-shadows")
		}
		inner[x.v] = t
		c.predicate(x.where, inner, inner)
		return tyBool
	case *xPatComp:
		if len(x.path.rels) == 0 {
			return c.bad()
		}
		c.bindsAgain(pathNames(x.path), vars)
		inner := c.pattern([]*scopePath{x.path}, vars, false)
		c.predicate(x.where, inner, inner)
		c.tag("pattern-comprehension")
		return c.element(x.out, inner)
	case *xPattern:
		if len(x.path.rels) == 0 || x.path.v != "" {
			return c.bad()
		}
		c.pattern([]*scopePath{x.path}, vars, true)
		c.tag("pattern-predicate")
		return tyBool
	case *xSub:
		if len(x.body) == 0 {
			return c.bad()
		}
		for i, cl := range x.body {
			_, isMatch := cl.(*cMatch)
			if p, ok := cl.(*cProj); !isMatch && (!ok || p.ret || i == 0 || i == len(x.body)-1) {
				return c.bad()
			}
		}
		c.bindsAgain(clauseBindings(x.body), vars)
		for _, cl := range x.body {
			if m, ok := cl.(*cMatch); ok && slices.ContainsFunc(append(names(m.where), clauseBindings(x.body)...), func(v string) bool { return c.unwound[v] }) {
				c.tag("subquery-reads-unwound-entity")
			}
		}
		c.inner++
		keep := c.keep
		c.keep = vars
		c.clauses(x.body, vars)
		c.keep = keep
		c.inner--
		if x.kind == "EXISTS" {
			c.tag("exists-subquery")
			return tyBool
		}
		c.tag("count-subquery")
		return tyInt
	}
	return c.bad()
}

func (c *scopeChecker) binary(x *xBin, vars scopeVars) scopeType {
	l, r := c.expr(x.l, vars), c.expr(x.r, vars)
	switch x.op {
	case "-", "*", "/", "%", "^", "=~":
		return c.typedBinary(x, l, r)
	case "=", "<>":
		if (l == tyVal || r == tyVal) && typedOperand(l) && typedOperand(r) {
			return tyBool
		}
	case "AND", "OR":
		if l != tyBool || r != tyBool {
			return c.bad()
		}
		return tyBool
	case "+":
		if l != tyInt || r != tyInt {
			return c.typedBinary(x, l, r)
		}
		return tyInt
	case "IN":
		if listOf[l] == tyAny || r != listOf[l] {
			return c.bad()
		}
		return tyBool
	case "<", ">=", ">", "<=":
		if l != tyInt || r != tyInt {
			return c.bad()
		}
		return tyBool
	}
	if l != r && !c.undefined || l != tyInt && l != tyNode && l != tyRel && l != tyAny {
		return c.bad()
	}
	return tyBool
}

func (c *scopeChecker) list(x xList, vars scopeVars) scopeType {
	if len(x) == 0 {
		return c.bad()
	}
	t := tyAny
	for _, e := range x {
		if _, null := e.(xNull); null {
			continue
		}
		et := c.expr(e, vars)
		if t != tyAny && et != t {
			if !typedOperand(et) || !typedOperand(t) {
				return c.bad()
			}
			et = tyVal
		}
		t = et
	}
	if t == tyAny || listOf[t] == tyAny {
		return c.bad()
	}
	return listOf[t]
}

// bindsAgain tags a subquery or a comprehension that binds a name which an earlier
// clause bound and which is no longer in scope.
func (c *scopeChecker) bindsAgain(bound []string, vars scopeVars) {
	for _, v := range bound {
		_, visible := vars[v]
		if _, was := c.ever[v]; was && !visible {
			c.tag("inner-binds-dropped")
		}
	}
}

func (c *scopeChecker) element(x scopeExpr, vars scopeVars) scopeType {
	t := listOf[c.expr(x, vars)]
	if t == tyAny {
		return c.bad()
	}
	return t
}

func (c *scopeChecker) function(x *xFn, vars scopeVars) scopeType {
	args := make([]scopeType, len(x.args))
	for i, a := range x.args {
		args[i] = c.expr(a, vars)
	}
	if _, ok := temporals[x.name]; ok {
		return c.temporalFunction(x, args)
	}
	one := func(want ...scopeType) bool { return len(args) == 1 && slices.Contains(want, args[0]) }
	switch {
	case x.name == "id" && one(tyNode, tyRel), x.name == "length" && one(tyPath), x.name == "size" && one(tyNodes, tyRels, tyInts, tyVals):
		return tyInt
	case x.name == "nodes" && one(tyPath):
		return tyNodes
	case x.name == "relationships" && one(tyPath):
		return tyRels
	case x.name == "type" && one(tyRel):
		return tyString
	case x.name == "coalesce" && len(args) == 2 && args[0] == args[1] && args[0] == tyInt:
		return tyInt
	case x.name == "coalesce" && len(args) == 2 && typedOperand(args[0]) && typedOperand(args[1]):
		return tyVal
	}
	return c.bad()
}
