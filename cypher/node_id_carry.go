package cypher

// node_id_carry.go — carrying a node through WITH and through a grouping key as
// its id (rmp #3326).
//
// A plan's rows carry a node bound by a pattern as its raw id: an
// expr.IntegerValue in the node's column. Until rmp #3326 every WITH that
// projected a bare node variable (`WITH c`, `WITH DISTINCT m, c`) and every
// aggregation grouped by one (`WITH c, count(x)`) replaced that id with a whole
// expr.NodeValue, copying every property of the node into a map, although the
// clauses after it usually read one property of the node or only its identity.
// On the Portal BASE catalogue that copy was 57 % of all bytes allocated, and a
// grouping key retained one whole node per group for the life of the
// aggregation (docs/benchmarks/portalbase-results.md, P1).
//
// The id is the node's identity, and every reader of a node column above such a
// projection already accepts it, because a MATCH column holds nothing else: the
// projection's node fast path, the row-context builder ([populateRowCtx]), the
// expand and pattern operators ([nodeIDFromValue]), DISTINCT and grouping
// ([expr.Equivalent] compares a node by its id). The value is materialised by
// the reader that needs it — at the latest by the RETURN projection — and only
// for the rows that reach it.
//
// # When the id is carried
//
// Two conditions, both required:
//
//   - The statement is read-only at a pinned snapshot ([buildOpts.pinnedRead]).
//     Materialising later then reads the same state as materialising now. On a
//     writing statement a later read could observe a write the earlier one
//     predates, so nothing changes there.
//   - The projection or aggregation is a CARRIER: another Projection or
//     EagerAggregation of the same plan reads its rows, through operators that
//     pass a node column through as a node — see [collectNodeIDCarriers]. The
//     RETURN projection is never a carrier: its rows reach the result, and the
//     values returned to the caller must be whole nodes.
//
// A WITH item additionally keeps the materialisation when its output name has a
// scalar fact (see [aliasHasScalarFact]): a reader of that name would forward an
// id as an integer instead of upgrading it.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// collectNodeIDCarriers returns the Projection and EagerAggregation nodes of the
// plan rooted at root whose output rows are read by another Projection or
// EagerAggregation of the same plan, or nil when there is none.
//
// The walk follows only operators that pass a node column of their input row
// through unchanged, as a node: Selection, Sort, Top, Limit, Skip, Distinct,
// Eager, Unwind, the three expands, and the OUTER side of the apply family. Every
// other operator — a UNION, a path builder, the inner side of an apply (its
// values may be collected into a list or seeded into a subquery), a write — ends
// the chain: nothing below it is a carrier until the next re-projection below it
// starts a new chain.
//
// The result is a slice, not a set: a plan holds a handful of projections and the
// membership test is a short scan with no allocation.
func collectNodeIDCarriers(root ir.LogicalPlan) []ir.LogicalPlan {
	var out []ir.LogicalPlan
	walkNodeIDCarriers(root, false, &out)
	return out
}

// idCarriersOf is [collectNodeIDCarriers] of root, walked once for a cached plan (rmp
// #3381). The result is read-only.
func (b *buildOpts) idCarriersOf(root ir.LogicalPlan) []ir.LogicalPlan {
	if b.layoutMemo == nil {
		return collectNodeIDCarriers(root)
	}
	return planFact(b.layoutMemo, &b.layoutMemo.idCarriers, root, collectNodeIDCarriers)
}

// walkNodeIDCarriers is the walk of [collectNodeIDCarriers]: consumed reports
// that a re-projection above p reads p's rows. A plain recursive function, not a
// closure, so the walk allocates nothing but the result.
func walkNodeIDCarriers(p ir.LogicalPlan, consumed bool, out *[]ir.LogicalPlan) {
	switch n := p.(type) {
	case nil:
		return
	case *ir.Projection:
		if consumed && projectsVariable(n) {
			*out = append(*out, n)
		}
		walkNodeIDCarriers(n.Child, true, out)
	case *ir.EagerAggregation:
		if consumed && groupsByVariable(n) {
			*out = append(*out, n)
		}
		walkNodeIDCarriers(n.Child, true, out)
	case *ir.Selection:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Sort:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Top:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Limit:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Skip:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Distinct:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Eager:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.EntityCheck:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Unwind:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Expand:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.OptionalExpand:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.VarLengthExpand:
		walkNodeIDCarriers(n.Child, consumed, out)
	case *ir.Apply:
		walkNodeIDCarriers(n.Outer, consumed, out)
		walkNodeIDCarriers(n.Inner, false, out)
	case *ir.OptionalApply:
		walkNodeIDCarriers(n.Outer, consumed, out)
		walkNodeIDCarriers(n.Inner, false, out)
	case *ir.CorrelatedApply:
		walkNodeIDCarriers(n.Outer, consumed, out)
		walkNodeIDCarriers(n.Inner, false, out)
	case *ir.SemiApply:
		walkNodeIDCarriers(n.Outer, consumed, out)
		walkNodeIDCarriers(n.Inner, false, out)
	case *ir.AntiSemiApply:
		walkNodeIDCarriers(n.Outer, consumed, out)
		walkNodeIDCarriers(n.Inner, false, out)
	default:
		for _, c := range p.Children() {
			walkNodeIDCarriers(c, false, out)
		}
	}
}

// projectsVariable reports whether p has a bare-variable item, the only kind a
// carrier changes. Recording only such projections keeps the carrier slice — and
// its allocation — off every plan that has nothing to carry.
func projectsVariable(p *ir.Projection) bool {
	for i := range p.Items {
		if _, ok := p.Items[i].Expr.(*ast.Variable); ok {
			return true
		}
	}
	return false
}

// groupsByVariable reports whether a has a bare-variable grouping key, the only
// kind a carrier changes; see [projectsVariable].
func groupsByVariable(a *ir.EagerAggregation) bool {
	for _, e := range a.GroupByExprs {
		if _, ok := e.(*ast.Variable); ok {
			return true
		}
	}
	return false
}

// carriesNodeIDs reports whether the projection or aggregation p carries a plain
// node as its id: p is a carrier of the plan being built and the statement is a
// pinned read. A nil receiver reports false.
func (b *buildOpts) carriesNodeIDs(p ir.LogicalPlan) bool {
	if b == nil || !b.pinnedRead {
		return false
	}
	for _, c := range b.nodeIDCarriers {
		if sameCarrier(c, p) {
			return true
		}
	}
	return false
}

// sameCarrier reports whether the plan node p being built is the carrier c. An
// aggregation is matched by its child as well as by identity: the build may
// replace it with a shallow copy (rmp #2657's count(v) → count(*) rewrite,
// [rewriteCountVarToCountStar]) that keeps the child, which no other node of the
// plan shares.
func sameCarrier(c, p ir.LogicalPlan) bool {
	if c == p {
		return true
	}
	ca, ok := c.(*ir.EagerAggregation)
	if !ok {
		return false
	}
	pa, ok := p.(*ir.EagerAggregation)
	return ok && ca.Child != nil && ca.Child == pa.Child
}

// aliasHasScalarFact reports whether name carries a scalar-column fact, which
// makes a reader of the name forward its cell instead of upgrading a node id. A
// projection item that would carry a node id under such a name materialises the
// node instead (rmp #3326). A nil receiver reports false.
func (b *buildOpts) aliasHasScalarFact(name string) bool {
	if b == nil {
		return false
	}
	if _, ok := b.scalarCols[name]; ok {
		return true
	}
	if _, ok := b.projAliasScalarCols[name]; ok {
		return true
	}
	_, ok := b.aggKeyScalarCols[name]
	return ok
}

// nodeRefsUse returns, for an expression the scalar-use analysis does not
// classify, the names it can read, each marked needsWholeNode — or nil when the
// expression can read a variable without spelling its name (rmp #3326).
//
// A row context built from it with [newRefsRowBindPlan] loads exactly what the
// eager, ungated context loads for every name the expression can read, and omits
// the rest. That omission is what keeps a carried node id cheap: before rmp #3326
// the column held a whole node, which an eager context forwarded for free; it now
// holds the id, which an eager context would materialise on every row even when
// the expression never names the variable.
//
// The walk is an ALLOWLIST: every expression kind it does not recognise makes it
// answer nil, so a kind added later cannot be read past. It answers nil for a
// subquery expression, whose body can import the outer row as a whole (`WITH *`).
// The names collected are a superset of the ones read: a comprehension's own
// variable, a pattern's new variable and a reduce accumulator are collected too,
// which can only load a variable that is not needed.
func nodeRefsUse(e ast.Expression) map[string]*nodeScalarUse {
	var names []string
	ok := true
	addName := func(n *string) {
		if n != nil {
			names = append(names, *n)
		}
	}
	var walk func(x ast.Expression)
	walkPath := func(pp *ast.PathPattern) {
		if pp == nil {
			return
		}
		addName(pp.Variable)
		for el := pp.Head; el != nil; el = el.Next {
			if r := el.Relationship; r != nil {
				addName(r.Variable)
				walk(r.Properties)
			}
			if n := el.Node; n != nil {
				addName(n.Variable)
				walk(n.Properties)
			}
		}
	}
	walk = func(x ast.Expression) {
		if !ok {
			return
		}
		switch v := x.(type) {
		case nil:
		case *ast.Variable:
			names = append(names, v.Name)
		case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
			*ast.BoolLiteral, *ast.NullLiteral, *ast.OverflowIntLit,
			*ast.StarLiteral, *ast.Parameter:
		case *ast.Property:
			walk(v.Receiver)
		case *ast.LabelPredicate:
			walk(v.Receiver)
		case *ast.FunctionInvocation:
			for _, a := range v.Args {
				walk(a)
			}
		case *ast.BinaryOp:
			walk(v.Left)
			walk(v.Right)
		case *ast.UnaryOp:
			walk(v.Operand)
		case *ast.CaseExpression:
			walk(v.Subject)
			for _, alt := range v.Alternatives {
				if alt != nil {
					walk(alt.Condition)
					walk(alt.Consequent)
				}
			}
			walk(v.ElseExpr)
		case *ast.ListLiteral:
			for _, el := range v.Elements {
				walk(el)
			}
		case *ast.MapLiteral:
			for _, val := range v.Values {
				walk(val)
			}
		case *ast.SubscriptExpr:
			walk(v.Expr)
			walk(v.Index)
		case *ast.SliceExpr:
			walk(v.Expr)
			walk(v.From)
			walk(v.To)
		case *ast.ListComprehension:
			names = append(names, v.Variable)
			walk(v.Source)
			walk(v.Predicate)
			walk(v.Projection)
		case *ast.ReduceExpr:
			names = append(names, v.AccVar, v.ElemVar)
			walk(v.Init)
			walk(v.Source)
			walk(v.Projection)
		case *ast.MapProjection:
			walk(v.Subject)
			for _, it := range v.Items {
				if it != nil {
					walk(it.Value)
				}
			}
		case *ast.PatternComprehension:
			addName(v.Variable)
			walkPath(v.Pattern)
			walk(v.Predicate)
			walk(v.Projection)
		case *ast.PathPattern:
			walkPath(v)
		default:
			ok = false
		}
	}
	walk(e)
	if !ok {
		return nil
	}
	uses := make(map[string]*nodeScalarUse, len(names))
	for _, n := range names {
		if _, seen := uses[n]; !seen {
			uses[n] = &nodeScalarUse{keys: map[string]struct{}{}, presenceKeys: map[string]struct{}{}, needsWholeNode: true}
		}
	}
	return uses
}

// countCaseRefUse returns the scalar-use analysis of the count() argument e
// with ONE variable bound as a node reference, or nil when e is not of the shape
// that permits it (rmp #3326). The shape is a CASE expression whose every result
// — each THEN and the ELSE — is either the same bare variable n or null (an
// absent ELSE included), and whose subject and conditions do not name n:
//
//	count(DISTINCT CASE WHEN won IS NOT NULL THEN c END)
//
// Its value is n or null. count() only tests it for null, and a DISTINCT count
// compares the values it keeps by [expr.Equivalent], which compares two nodes by
// their ids — so the raw id of a plain node answers both exactly as the whole
// node does. All the results come from ONE column, so no value of another kind
// can meet an id and compare differently with it than with the node (an integer
// equals a float of the same magnitude; a node does not).
//
// n's use keeps needsWholeNode and adds nodeRefOnly, as [newAggregationNodeRefEval]
// does: only a plain node binding takes the raw id; a relationship, a path or a
// scalar column is bound as before. The returned map is a fresh copy of the
// analysis with n's entry replaced; its other values are shared and never
// mutated.
func countCaseRefUse(e ast.Expression) map[string]*nodeScalarUse {
	ce, ok := e.(*ast.CaseExpression)
	if !ok || len(ce.Alternatives) == 0 {
		return nil
	}
	name := ""
	result := func(x ast.Expression) bool {
		switch v := x.(type) {
		case nil, *ast.NullLiteral:
			return true
		case *ast.Variable:
			if name == "" {
				name = v.Name
			}
			return v.Name == name
		}
		return false
	}
	for _, alt := range ce.Alternatives {
		if alt == nil || !result(alt.Consequent) {
			return nil
		}
	}
	if !result(ce.ElseExpr) || name == "" {
		return nil
	}
	// n must not be read anywhere but in a result position.
	reads := func(x ast.Expression) bool {
		if x == nil {
			return false
		}
		refs := nodeRefsUse(x)
		if refs == nil {
			return true
		}
		_, named := refs[name]
		return named
	}
	if reads(ce.Subject) {
		return nil
	}
	for _, alt := range ce.Alternatives {
		if reads(alt.Condition) {
			return nil
		}
	}
	uses, bail := analyseNodeScalarUse(e)
	if bail {
		return nil
	}
	out := make(map[string]*nodeScalarUse, len(uses))
	for k, u := range uses {
		out[k] = u
	}
	out[name] = &nodeScalarUse{
		keys:           map[string]struct{}{},
		presenceKeys:   map[string]struct{}{},
		needsWholeNode: true,
		nodeRefOnly:    true,
	}
	return out
}

// caseResultVar returns the first bare variable among the results of the CASE expression e, the
// only one when [countCaseRefUse] admits e, or "" when there is none.
func caseResultVar(e ast.Expression) string {
	ce, ok := e.(*ast.CaseExpression)
	if !ok {
		return ""
	}
	for _, alt := range ce.Alternatives {
		if v, isVar := alt.Consequent.(*ast.Variable); isVar {
			return v.Name
		}
	}
	if v, isVar := ce.ElseExpr.(*ast.Variable); isVar {
		return v.Name
	}
	return ""
}

// newOwnedExprPlan is the binding plan of a closure whose result can be retained
// or escape into a row — a sort key, an UNWIND list (rmp #3326). Evaluated with
// [evalRowPooledOwned], it loads only the variables e names: whole when e can
// return the variable itself, partially when e reads it only through scalar
// shapes — the values handed to e are freshly allocated, never drawn from a
// pooled arena, which is the argument [newAggregationEval] makes for the
// aggregation pre-projection (rmp #2890). An expression the analysis cannot
// classify gets [newRefsRowBindPlan]: every name it can read, whole, on fresh
// slots.
func newOwnedExprPlan(rs rowSchema, bopts *buildOpts, g *lpg.ReadView[string, float64], e ast.Expression) *rowBindPlan {
	uses, bail := analyseNodeScalarUseFor(bopts, e)
	if bail {
		return newRefsRowBindPlan(nil, rs, bopts, g, nodeRefsUseFor(bopts, e))
	}
	return newRowBindPlan(rs, bopts, g, uses)
}

// caseCarryUses returns the binding analysis under which the WITH item e of a
// carrier projection is evaluated so that it yields a node as its id (rmp
// #3335), or false when e is not of the shape that permits it.
//
// The shape is a CASE expression whose every result — each THEN and the ELSE —
// is a bare variable or null (an absent ELSE included), each such variable a
// plain node binding under the facts the build holds now, and whose subject and
// conditions read those variables, if at all, only through the shapes a lazy
// node answers (n.k, n:Label, n IS NULL):
//
//	WITH c, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
//
// Its value is one of those nodes or null. A result variable the conditions do
// not read is bound as its raw cell (nodeRefOnly); one they read is bound as a
// freshly allocated lazy node, which [nodeAsID] turns back into the id
// before the value leaves the item. Every other variable keeps the analysis of
// the conditions. The value the item emits is therefore the raw cell of the
// chosen variable, exactly what a carrier emits for a bare node item, and the
// item's alias takes no scalar fact ([boundaryItemIsScalar]), so every reader of
// it materialises the id as it materialises a MATCH-bound node.
func caseCarryUses(e ast.Expression, bopts *buildOpts) (map[string]*nodeScalarUse, bool) {
	ce, ok := e.(*ast.CaseExpression)
	if !ok || len(ce.Alternatives) == 0 || bopts == nil {
		return nil, false
	}
	var results []string
	seen := map[string]struct{}{}
	result := func(x ast.Expression) bool {
		switch v := x.(type) {
		case nil, *ast.NullLiteral:
			return true
		case *ast.Variable:
			if _, dup := seen[v.Name]; !dup {
				seen[v.Name] = struct{}{}
				results = append(results, v.Name)
			}
			return true
		}
		return false
	}
	conds := &ast.CaseExpression{Subject: ce.Subject, Alternatives: make([]*ast.CaseAlternative, len(ce.Alternatives))}
	for i, alt := range ce.Alternatives {
		if alt == nil || !result(alt.Consequent) {
			return nil, false
		}
		conds.Alternatives[i] = &ast.CaseAlternative{Condition: alt.Condition, Consequent: &ast.NullLiteral{}}
	}
	if !result(ce.ElseExpr) || len(results) == 0 {
		return nil, false
	}
	for _, n := range results {
		bv, _ := resolveBoundVar(schemaBinding{name: n}, bopts, nil)
		if bv.kind&(bindEntityKinds|bindScalarPassThrough) != 0 || bopts.aliasHasScalarFact(n) {
			return nil, false
		}
	}
	uses, bail := analyseNodeScalarUse(conds)
	if bail {
		return nil, false
	}
	for _, n := range results {
		u, read := uses[n]
		switch {
		case !read:
			uses[n] = &nodeScalarUse{
				keys:           map[string]struct{}{},
				presenceKeys:   map[string]struct{}{},
				needsWholeNode: true,
				nodeRefOnly:    true,
			}
		case u.nodeRefOnly:
			// Read only by a null test: the raw cell answers it and is the id.
		case u.needsWholeNode || u.hasScalarFnNeed():
			return nil, false
		}
	}
	return uses, true
}

// nodeAsID returns the id of v when v is a node, in whatever form a cell holds one, and v
// itself otherwise. It makes the one form that a node has where only its identity is read: in a
// column of a carrier, in the key of a group, under count(DISTINCT). There a column can bring
// the same node in two forms, which are not equivalent (rmp #3783): the zero-length path of
// `(a)-[*0..1]->(b)` hands on the cell of a, a whole node when a projection or a parallel scan
// built it, and a real hop the id of b (rmp #4149); a CASE item takes its results from several
// columns. The caller has established that the column holds nodes, so an id cannot meet a
// number.
func nodeAsID(v expr.Value) expr.Value {
	if id, ok := expr.LazyNodeID(v); ok {
		return expr.IntegerValue(id)
	}
	return v
}

// caseItemCarriesID reports whether the projection item (e, name) is a CASE
// item that carries a node as its id: the projection is a carrier (carrying
// reports it), the alias has no scalar fact, and [caseCarryUses] admits e. The
// build of the item, the scalar-fact registration after the item loop and the
// scope boundary all ask it, against the same facts, so they agree.
func caseItemCarriesID(carrying bool, e ast.Expression, name string, bopts *buildOpts) bool {
	if !carrying || bopts == nil || bopts.aliasHasScalarFact(name) {
		return false
	}
	_, ok := caseCarryUses(e, bopts)
	return ok
}
