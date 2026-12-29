package ir

// clause_values.go — the values of an updating clause that read the graph (rmp #4139).
//
// openCypher evaluates a statement clause by clause: an updating clause reads the graph as
// the clause before it left it. The write operators compute their values row by row, while
// they write, so a subquery, a pattern comprehension or a pattern predicate in a value saw
// what the clause had written for the rows before, and the stored values depended on the
// order of the rows: over three nodes, `SET n.c = COUNT { (m:A) WHERE m.c IS NULL }`
// stored 3, 2 and 1.
//
// Such a value is therefore computed below the write operators, by an [Unwind] of a list
// of one, which adds a column to the row. [translator.isolateWrites] then finds the read in
// the plan below the clause and puts the [Eager] between the two, as it does for the reads
// of an earlier clause. Neo4j does the same for CREATE: IsolateSubqueriesInMutatingPatterns
// moves the expression to a WITH before the clause (2025.12.1; study only).
//
// Only a value the clause can change is moved, so `SET n.degree = COUNT { (n)--() }`
// streams. A value without a pattern or a subquery stays where it is, and reads the
// properties of its row after the writes before it, as `SET n.a = 1, n.b = n.a` does in
// every implementation.
//
// Two clauses keep the visibility by row, as in Neo4j. MERGE is not touched: each row finds
// what the one before created. The body of a FOREACH runs for one element after the other,
// so each clause of it reads what the elements before left; only the list of the FOREACH is
// a value of the clause itself.

import "github.com/FlavioCFOliveira/GoGraph/cypher/ast"

// takeValues returns uc with a variable in place of each of its values that reads what the
// clause writes, and child under the operators that bind those variables. uc is not
// changed: the result is a copy, or uc itself when there is no such value.
func (t *translator) takeValues(uc ast.UpdatingClause, child LogicalPlan) (ast.UpdatingClause, LogicalPlan) {
	v := clauseValues{t: t, uc: uc, plan: child}
	switch x := uc.(type) {
	case *ast.Create:
		if x.Pattern != nil {
			return v.create(x), v.plan
		}
	case *ast.Set:
		items := make([]*ast.SetItem, len(x.Items))
		for i, it := range x.Items {
			cp := *it
			cp.Target = v.target(it.Target)
			cp.Value = v.assigned(it)
			items[i] = &cp
		}
		if v.taken {
			cp := *x
			cp.Items = items
			return &cp, v.plan
		}
	case *ast.Remove:
		items := make([]*ast.RemoveItem, len(x.Items))
		for i, it := range x.Items {
			cp := *it
			cp.Target = v.target(it.Target)
			items[i] = &cp
		}
		if v.taken {
			cp := *x
			cp.Items = items
			return &cp, v.plan
		}
	case *ast.Delete:
		if es := v.list(x.Expressions); v.taken {
			cp := *x
			cp.Expressions = es
			return &cp, v.plan
		}
	case *ast.DetachDelete:
		if es := v.list(x.Expressions); v.taken {
			cp := *x
			cp.Expressions = es
			return &cp, v.plan
		}
	case *ast.Foreach:
		if e := v.take(x.Expr, nil); v.taken {
			cp := *x
			cp.Expr = e
			return &cp, v.plan
		}
	}
	return uc, child
}

// clauseValues moves the values of one updating clause ([translator.takeValues]).
type clauseValues struct {
	t     *translator
	uc    ast.UpdatingClause
	plan  LogicalPlan // the plan below the clause, with the values taken so far
	taken bool
	// bound and writes describe the clause; they are computed for the first value that
	// reads the graph.
	known  bool
	bound  nameView
	writes writeSet
}

// create is [translator.takeValues] for a CREATE. The value of a property may name an
// element that the clause creates, and cannot be computed before it: its parts that do not
// name one are taken in its place.
func (v *clauseValues) create(c *ast.Create) ast.UpdatingClause {
	own := map[string]struct{}{}
	reads := false
	for _, pp := range c.Pattern.Paths {
		for el := pp.Head; el != nil; el = el.Next {
			if np := el.Node; np != nil {
				reads = reads || readsGraph(np.Properties)
				if np.Variable != nil {
					own[*np.Variable] = struct{}{}
				}
			}
			if rp := el.Relationship; rp != nil {
				reads = reads || readsGraph(rp.Properties)
				if rp.Variable != nil {
					own[*rp.Variable] = struct{}{}
				}
			}
		}
		if pp.Variable != nil {
			own[*pp.Variable] = struct{}{}
		}
	}
	if !reads {
		return c
	}
	v.describe()
	for name := range own {
		if v.bound.has(name) {
			delete(own, name)
		}
	}
	paths := make([]*ast.PathPattern, len(c.Pattern.Paths))
	for i, pp := range c.Pattern.Paths {
		cp := *pp
		link := &cp.Head
		for el := pp.Head; el != nil; el = el.Next {
			step := *el
			if el.Node != nil {
				np := *el.Node
				np.Properties = v.entries(np.Properties, own)
				step.Node = &np
			}
			if el.Relationship != nil {
				rp := *el.Relationship
				rp.Properties = v.entries(rp.Properties, own)
				step.Relationship = &rp
			}
			*link = &step
			link = &step.Next
		}
		paths[i] = &cp
	}
	if !v.taken {
		return c
	}
	out, pattern := *c, *c.Pattern
	pattern.Paths = paths
	out.Pattern = &pattern
	return &out
}

// target takes from the target of an item what it computes: the entity, and the key of
// `n[key]`. A label item and a whole entity have a plain variable.
func (v *clauseValues) target(e ast.Expression) ast.Expression {
	switch e.(type) {
	case *ast.Property, *ast.SubscriptExpr:
		return ast.MapParts(e, func(part ast.Expression) ast.Expression { return v.take(part, nil) })
	}
	return e
}

// assigned takes the value of a SET item. A copy of a whole entity reads its properties when
// it is written, so what is taken in its place is the map of them.
func (v *clauseValues) assigned(it *ast.SetItem) ast.Expression {
	if _, whole := it.Target.(*ast.Variable); !whole || !readsGraph(it.Value) {
		return v.take(it.Value, nil)
	}
	if _, isMap := it.Value.(*ast.MapLiteral); isMap {
		return v.entries(it.Value, nil)
	}
	properties := &ast.FunctionInvocation{Name: "properties", Args: []ast.Expression{it.Value}}
	if taken := v.take(properties, nil); taken != ast.Expression(properties) {
		return taken
	}
	return it.Value
}

func (v *clauseValues) list(es []ast.Expression) []ast.Expression {
	out := make([]ast.Expression, len(es))
	for i, e := range es {
		out[i] = v.take(e, nil)
	}
	return out
}

// entries takes the values of a property map, each on its own.
func (v *clauseValues) entries(props ast.Expression, own map[string]struct{}) ast.Expression {
	if _, isMap := props.(*ast.MapLiteral); !isMap {
		return props
	}
	return ast.MapParts(props, func(value ast.Expression) ast.Expression { return v.take(value, own) })
}

// take returns the variable that holds the value of e, computed before the clause writes,
// or e when the clause cannot change what it reads. e is taken whole, because its other
// parts may decide whether the read is made at all, as a CASE does. own names what is not
// bound below the clause: of an e that names one, the parts that do not are taken.
func (v *clauseValues) take(e ast.Expression, own map[string]struct{}) ast.Expression {
	if !readsGraph(e) {
		return e
	}
	v.describe()
	var r readSet
	patternReads(e, v.bound.has, &r)
	expressionReads(e, v.bound.has, func(string) bool { return false }, &r)
	if !conflicts(&r, &v.writes) {
		return e
	}
	if len(own) > 0 && readsName(e, func(name string) bool { return has(own, name) }) {
		inner := own
		switch x := e.(type) {
		case *ast.ListComprehension:
			inner = withNames(own, x.Variable)
		case *ast.ReduceExpr:
			inner = withNames(own, x.AccVar, x.ElemVar)
		}
		return ast.MapParts(e, func(part ast.Expression) ast.Expression { return v.take(part, inner) })
	}
	name := v.t.freshAnonVar()
	list := &ast.ListLiteral{Elements: []ast.Expression{e}}
	if !v.t.inForeach {
		v.plan = v.t.isolateReads(&ast.Unwind{Expr: list, Variable: name}, v.plan)
	}
	v.plan = NewUnwindExpr(list.String(), list, name, v.plan)
	v.taken = true
	return &ast.Variable{Name: name}
}

func (v *clauseValues) describe() {
	if v.known {
		return
	}
	v.known = true
	v.bound = v.t.facts(v.plan).live
	v.writes = clauseWrites(v.uc, v.bound)
}

// withNames returns a copy of set with names added.
func withNames(set map[string]struct{}, names ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(set)+len(names))
	for name := range set {
		out[name] = struct{}{}
	}
	for _, name := range names {
		out[name] = struct{}{}
	}
	return out
}

// readsGraph reports whether e holds a pattern or a subquery.
func readsGraph(e ast.Expression) bool {
	if e == nil {
		return false
	}
	for n := range ast.Walk(e) {
		switch n.(type) {
		case *ast.PathPattern, *ast.PatternComprehension, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
			return true
		}
	}
	return false
}
