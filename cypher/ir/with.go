package ir

import (
	"maps"
	"math"
	"reflect"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/sortseam"
)

// with.go — WITH pipeline-boundary translation.
//
// A WITH clause introduces a scope boundary: variables not projected through
// the WITH are dropped from the downstream plan. The translation strategy is:
//
//  1. [translator.project], which RETURN shares, emits the Projection of the items,
//     over an EagerAggregation when one of them aggregates.
//  2. [applyProjectionTail] adds DISTINCT, ORDER BY, SKIP and LIMIT.
//  3. A WHERE predicate on WITH wraps the result, or its child, in a Selection.
//
// translateWith is called from translator.go.

// translateWith converts a WITH clause into a logical plan subtree.
//
// The WHERE of a WITH filters the results of the clause (openCypher 9, WHERE:
// "filters the results of a WITH clause"; the grammar places it last, `WITH <return
// statement body> [<order by and page clause>] [<where clause>]`), so it runs after
// aggregation, DISTINCT, ORDER BY, SKIP and LIMIT. It sees the new aliases and, when
// the projection keeps one row per row, the variables bound before the clause
// (WithWhere7).
//
// When the filter gives the same rows below the projection it is placed there, where
// it can become an index seek: every alias it reads is replaced by its source
// expression. [filterAboveWith] says when it is not the same.
func (t *translator) translateWith(w *ast.With, child LogicalPlan) (LogicalPlan, error) {
	proj, err := t.expandStar(w.Projection, child)
	if err != nil {
		return nil, err
	}
	if proj != w.Projection {
		expanded := *w
		expanded.Projection = proj
		w = &expanded
	}
	if w.Where != nil {
		// A predicate that repeats a projected expression reads its column, whatever
		// its variables are called above: `WITH NOT a AS a WHERE NOT a` keeps the
		// rows whose new a is true.
		if cols, _ := projectedColumns(w.Projection); !cols.empty() {
			if name, ok := cols.column(w.Where.Predicate); ok {
				where := *w.Where
				where.Predicate = &ast.Variable{Name: name}
				cp := *w
				cp.Where = &where
				w = &cp
			}
		}
	}
	hasAgg := hasAggregate(w.Projection)
	collapses := hasAgg || w.Projection.Distinct
	whereAbove := w.Where != nil && (filterAboveWith(w, hasAgg) || t.sortKeyMayFail(w.Projection, child))

	if w.Where != nil && !whereAbove {
		// When WITH is the first clause (no preceding reading clause) child is
		// nil — there is no scan leaf yet. Seed a single-row Argument so the
		// WHERE Selection has a valid, non-nil child. The Argument emits exactly
		// one empty row, which is the correct behaviour for a leading WITH: the
		// literal expressions in the projection are evaluated once per that row.
		if child == nil {
			child = NewArgument(nil)
		}
		pred := rewriteWithProjectionAliases(w.Where.Predicate, w.Projection)
		child, err = t.translateExistsPredicate(pred, child)
		if err != nil {
			return nil, err
		}
	}

	var above ast.Expression
	if whereAbove && !collapses {
		above = w.Where.Predicate
	}
	var (
		plan  LogicalPlan
		items []ProjectionItem
		tail  *ast.Projection
	)
	if w.Projection.All && len(w.Projection.Items) == 0 && t.facts(child).whole {
		plan, tail = child, orderByOverProjection(w.Projection)
	} else if plan, items, tail, err = t.project(w.Projection, child, above, false); err != nil {
		return nil, err
	}
	plan = applyProjectionTail(plan, tail)
	if whereAbove {
		pred := w.Where.Predicate
		if collapses {
			// Only the columns are left: a projected expression is read from its own.
			cols, parts := projectedColumns(w.Projection)
			pred = readColumns(pred, cols, parts)
		}
		plan, err = t.translateExistsPredicate(pred, plan)
		if err != nil {
			return nil, err
		}
	}
	return dropHidden(plan, items), nil
}

// project translates the items of the RETURN or WITH projection proj over child. It
// returns the plan, its items, hidden ones included, and the projection whose DISTINCT,
// ORDER BY, SKIP and LIMIT follow ([applyProjectionTail]).
//
// The rows above the plan hold its columns only. A sort key reads a projected
// expression from its column ([orderByOverProjection]); what else it reads of the scope
// below, and what the predicate where reads of it, crosses the projection in a hidden
// column. A projection that collapses rows, DISTINCT or aggregating, has none: the
// semantic analyser rejects a key that reads more than its columns. hoistKeys lets a key
// `n.k` cross as its value instead of its node ([hoistableSortKeyItem]).
func (t *translator) project(proj *ast.Projection, child LogicalPlan, where ast.Expression, hoistKeys bool) (LogicalPlan, []ProjectionItem, *ast.Projection, error) {
	tail := orderByOverProjection(proj)
	below, items, rewritten, err := t.hoistComprehensions(proj, child)
	if err != nil {
		return nil, nil, nil, err
	}
	if hasAggregate(proj) {
		agg, items := t.aggregate(rewritten, below)
		return NewProjection(items, agg), items, tail, nil
	}
	if len(items) == 0 {
		vars := t.starProjectionVars(below)
		if err := t.writeOut(len(vars)); err != nil {
			return nil, nil, nil, err
		}
		items = projectionItems(proj, vars)
	}
	live := t.facts(below).live
	if where != nil {
		// The WHERE of a WITH also sees the variables bound before the clause
		// (WithWhere7 [3]).
		items = appendWherePassthrough(items, where, live)
	}
	items, tail = appendOrderByPassthrough(items, tail, live, hoistKeys)
	return NewProjection(items, below), items, tail, nil
}

// hoistComprehensions is [translator.projectionsWithComprehensions] for the items of
// proj, but for an item that puts a comprehension beside an aggregate in one expression:
// it keeps its comprehensions, which are evaluated where the item is, above the
// aggregation. A column below it would be gone there.
func (t *translator) hoistComprehensions(proj *ast.Projection, child LogicalPlan) (LogicalPlan, []ProjectionItem, *ast.Projection, error) {
	in := *proj
	in.Items = slices.Clone(proj.Items)
	for i, it := range proj.Items {
		if containsAggregate(it.Expr) && holdsComprehension(extractAggregatesFromExpr(it.Expr, new([]AggregateExpr))) {
			cp := *it
			cp.Expr = &ast.NullLiteral{}
			in.Items[i] = &cp
		}
	}
	plan, items, out, err := t.projectionsWithComprehensions(&in, child)
	if err != nil {
		return nil, nil, nil, err
	}
	for i, it := range proj.Items {
		if in.Items[i] != it {
			out.Items[i] = it
		}
	}
	return plan, items, out, nil
}

// holdsComprehension reports whether e holds a pattern comprehension.
func holdsComprehension(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		if _, ok := n.(*ast.PatternComprehension); ok {
			return true
		}
	}
	return false
}

// filterAboveWith reports whether the WHERE of w must stay above the projection and
// its tail, because the same filter below them gives other rows:
//
//   - an aggregation folds other rows, and SKIP and LIMIT count other rows
//     (rmp #3844);
//   - a pattern or subquery that reads an alias would read nothing, as
//     [substVarRefs] leaves it untouched (rmp #3189);
//   - a comprehension whose variable the source of an alias names too would have that
//     variable renamed, which a pattern in the comprehension does not follow;
//   - after DISTINCT a pattern or subquery binds a variable anew when the WITH
//     dropped one of that name, and a non-deterministic call runs once per kept row,
//     or is the column whose expression it repeats (rmp #3864);
//   - an alias of a non-deterministic expression, `WITH rand() AS r WHERE r > 0.5`,
//     would be computed a second time for the projection.
func filterAboveWith(w *ast.With, hasAgg bool) bool {
	proj, pred := w.Projection, w.Where.Predicate
	if hasAgg || proj.Skip != nil || proj.Limit != nil {
		return true
	}
	aliases := projectionAliases(proj)
	if patternReadsAlias(pred, aliases) || capturesLocal(pred, aliases) || proj.Distinct && (holdsPattern(pred) || holdsNonDeterministicCall(pred)) {
		return true
	}
	maps.DeleteFunc(aliases, func(_ string, source ast.Expression) bool { return !holdsNonDeterministicCall(source) })
	if len(aliases) == 0 {
		return false
	}
	for n := range ast.Walk(pred) {
		if v, ok := n.(*ast.Variable); ok && aliases[v.Name] != nil {
			return true
		}
	}
	return false
}

// sortKeyMayFail reports whether evaluating a sort key of proj, over child, may end in an
// error. The filter of the WITH then stays above the sort: the key is evaluated for every
// row that reaches the clause, and a filter below would hide the error of a row it drops
// (rmp #3916).
func (t *translator) sortKeyMayFail(proj *ast.Projection, child LogicalPlan) bool {
	if len(proj.OrderBy) == 0 {
		return false
	}
	f := t.facts(child)
	aliases := projectionAliases(proj)
	for _, key := range proj.OrderBy {
		if key == nil {
			continue
		}
		e := key.Expr
		if v, ok := e.(*ast.Variable); ok && aliases[v.Name] != nil {
			e = aliases[v.Name]
		} else if p, ok := e.(*ast.Property); ok {
			// `WITH n AS m ORDER BY m.k` reads n.
			if v, ok := p.Receiver.(*ast.Variable); ok && aliases[v.Name] != nil {
				cp := *p
				cp.Receiver = aliases[v.Name]
				e = &cp
			}
		}
		if !neverFails(e, f) {
			return true
		}
	}
	return false
}

// neverFails reports whether e is of the forms whose evaluation over a row of f raises no
// error: a variable, a literal, a parameter, or a property of a variable that holds a node
// or null, which nothing has deleted.
func neverFails(e ast.Expression, f *planFacts) bool {
	switch e := e.(type) {
	case *ast.Variable, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		return true
	case *ast.Property:
		v, ok := e.Receiver.(*ast.Variable)
		return ok && f.nodes.has(v.Name) && !f.deletes
	}
	return false
}

// holdsNonDeterministicCall reports whether a call in e can give another value the
// next time ([IsNonDeterministicCall]).
func holdsNonDeterministicCall(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		if fn, ok := n.(*ast.FunctionInvocation); ok && IsNonDeterministicCall(fn) {
			return true
		}
	}
	return false
}

// capturesLocal reports whether a comprehension or a reduce in pred has a variable that a
// pattern inside it names and that the source of an alias names as well.
func capturesLocal(pred ast.Expression, aliases map[string]ast.Expression) bool {
	captures := func(local string, body ...ast.Expression) bool {
		if !slices.ContainsFunc(body, func(e ast.Expression) bool { return patternNames(e, local) }) {
			return false
		}
		for _, source := range aliases {
			if referencesOuterVar(source, func(name string) bool { return name == local }) {
				return true
			}
		}
		return false
	}
	for n := range ast.Walk(pred) {
		switch v := n.(type) {
		case *ast.ListComprehension:
			if captures(v.Variable, v.Predicate, v.Projection) {
				return true
			}
		case *ast.ReduceExpr:
			if captures(v.AccVar, v.Projection) || captures(v.ElemVar, v.Projection) {
				return true
			}
		}
	}
	return false
}

// holdsPattern reports whether e holds a pattern or a subquery.
func holdsPattern(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		switch n.(type) {
		case *ast.PathPattern, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
			return true
		}
	}
	return false
}

// dropHidden returns plan, the tail of a WITH that projects items, without the
// columns items holds only for its ORDER BY or WHERE ([ProjectionItem.Hidden]). The scope of
// the clause ends there: a column left in the row is taken for the variable by the
// next clause that names it, in `WITH b.k AS x ORDER BY b.j MATCH (b)` as in the
// subqueries the row seeds at run time (rmp #3826).
func dropHidden(plan LogicalPlan, items []ProjectionItem) LogicalPlan {
	if !slices.ContainsFunc(items, func(it ProjectionItem) bool { return it.Hidden }) {
		return plan
	}
	kept := make([]ProjectionItem, 0, len(items)-1)
	for _, it := range items {
		if !it.Hidden {
			kept = append(kept, ProjectionItem{Name: it.Name, Expression: it.Name, Expr: &ast.Variable{Name: it.Name}})
		}
	}
	return NewProjection(kept, plan)
}

// rewriteWithProjectionAliases returns a copy of pred in which every
// *ast.Variable reference whose name matches a projection alias introduced
// by proj is replaced with the alias's source expression. This lets a
// WHERE-on-WITH predicate that uses a new alias (`WITH x.foo AS y …
// WHERE y > 0`) be applied to the pre-projection row stream where x is
// in scope and y is not yet defined.
//
// Aliases are detected as ProjectionItem entries whose .Alias is non-nil
// and whose .Expr is not itself a bare ast.Variable with the same name
// (a self-alias `WITH x AS x` is a no-op and ignored).
func rewriteWithProjectionAliases(pred ast.Expression, proj *ast.Projection) ast.Expression {
	if pred == nil || proj == nil {
		return pred
	}
	aliasMap := projectionAliases(proj)
	if len(aliasMap) == 0 {
		return pred
	}
	return substVarRefs(pred, aliasMap)
}

// projectionAliases maps every alias proj introduces to its source expression,
// skipping self-aliases (`WITH x AS x`). It is nil when there is none.
func projectionAliases(proj *ast.Projection) map[string]ast.Expression {
	if proj == nil {
		return nil
	}
	var aliasMap map[string]ast.Expression
	for _, it := range proj.Items {
		if it == nil || it.Alias == nil || it.Expr == nil {
			continue
		}
		if v, isVar := it.Expr.(*ast.Variable); isVar && v.Name == *it.Alias {
			continue
		}
		if aliasMap == nil {
			aliasMap = make(map[string]ast.Expression, len(proj.Items))
		}
		aliasMap[*it.Alias] = it.Expr
	}
	return aliasMap
}

// patternReadsAlias reports whether a pattern, pattern comprehension or
// subquery inside pred names any key of aliases — as a variable in an
// expression (an inline property map, a WHERE, a subquery body) or as a pattern
// element. Those are exactly the expressions [substVarRefs] does not rewrite.
func patternReadsAlias(pred ast.Expression, aliases map[string]ast.Expression) bool {
	if pred == nil || len(aliases) == 0 {
		return false
	}
	for n := range ast.Walk(pred) {
		switch n.(type) {
		case *ast.PathPattern, *ast.PatternComprehension, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
		default:
			continue
		}
		for m := range ast.Walk(n) {
			var name *string
			switch v := m.(type) {
			case *ast.Variable:
				name = &v.Name
			case *ast.NodePattern:
				name = v.Variable
			case *ast.RelationshipPattern:
				name = v.Variable
			}
			if name != nil {
				if _, ok := aliases[*name]; ok {
					return true
				}
			}
		}
	}
	return false
}

// substVarRefs returns a copy of e in which any *ast.Variable whose name
// is a key in subst is replaced with the mapped expression. Non-leaf
// nodes are reconstructed only along the path that contains a substitution
// so unrelated subtrees keep their original pointers.
//
// The walk descends every expression that holds sub-expressions — a node it
// skipped kept its alias references, which then resolved to nothing below the
// projection, so `WITH [1] AS q WHERE q[0] = 1` filtered every row out
// (rmp #2922). A variable a list comprehension, a quantifier or a reduce binds
// is local to that expression: it shadows an alias of the same name in its
// body, and when a replacement itself names that variable, the local variable
// is renamed ([substScoped]) so the replacement keeps reading the outer one.
// Pattern and subquery expressions are left as they are: a pattern names a
// variable as a graph element, and an expression cannot stand in its place.
func substVarRefs(e ast.Expression, subst map[string]ast.Expression) ast.Expression { // case-per-AST-node dispatch
	if e == nil {
		return nil
	}
	switch n := e.(type) {
	case *ast.Variable:
		if repl, ok := subst[n.Name]; ok {
			return repl
		}
		return n
	case *ast.BinaryOp:
		return substBinaryOp(n, subst)
	case *ast.UnaryOp:
		op := substVarRefs(n.Operand, subst)
		if op == n.Operand {
			return n
		}
		cp := *n
		cp.Operand = op
		return &cp
	case *ast.Property:
		rec := substVarRefs(n.Receiver, subst)
		if rec == n.Receiver {
			return n
		}
		cp := *n
		cp.Receiver = rec
		return &cp
	case *ast.FunctionInvocation:
		newArgs, changed := substExprList(n.Args, subst)
		if !changed {
			return n
		}
		cp := *n
		cp.Args = newArgs
		return &cp
	case *ast.LabelPredicate:
		rec := substVarRefs(n.Receiver, subst)
		if rec == n.Receiver {
			return n
		}
		cp := *n
		cp.Receiver = rec
		return &cp
	case *ast.SubscriptExpr:
		return substSubscript(n, subst)
	case *ast.SliceExpr:
		return substSlice(n, subst)
	case *ast.ListLiteral:
		elems, changed := substExprList(n.Elements, subst)
		if !changed {
			return n
		}
		cp := *n
		cp.Elements = elems
		return &cp
	case *ast.MapLiteral:
		vals, changed := substExprList(n.Values, subst)
		if !changed {
			return n
		}
		cp := *n
		cp.Values = vals
		return &cp
	case *ast.CaseExpression:
		return substCaseExpression(n, subst)
	case *ast.MapProjection:
		return substMapProjection(n, subst)
	case *ast.ListComprehension:
		return substListComprehension(n, subst)
	case *ast.ReduceExpr:
		return substReduceExpr(n, subst)
	}
	return e
}

// substBinaryOp is the *ast.BinaryOp case of [substVarRefs].
func substBinaryOp(n *ast.BinaryOp, subst map[string]ast.Expression) ast.Expression {
	left := substVarRefs(n.Left, subst)
	right := substVarRefs(n.Right, subst)
	if left == n.Left && right == n.Right {
		return n
	}
	cp := *n
	cp.Left = left
	cp.Right = right
	return &cp
}

// substSubscript is the *ast.SubscriptExpr case of [substVarRefs].
func substSubscript(n *ast.SubscriptExpr, subst map[string]ast.Expression) ast.Expression {
	ex := substVarRefs(n.Expr, subst)
	idx := substVarRefs(n.Index, subst)
	if ex == n.Expr && idx == n.Index {
		return n
	}
	cp := *n
	cp.Expr = ex
	cp.Index = idx
	return &cp
}

// substSlice is the *ast.SliceExpr case of [substVarRefs].
func substSlice(n *ast.SliceExpr, subst map[string]ast.Expression) ast.Expression {
	ex := substVarRefs(n.Expr, subst)
	from := substVarRefs(n.From, subst)
	to := substVarRefs(n.To, subst)
	if ex == n.Expr && from == n.From && to == n.To {
		return n
	}
	cp := *n
	cp.Expr = ex
	cp.From = from
	cp.To = to
	return &cp
}

// substCaseExpression is the *ast.CaseExpression case of [substVarRefs].
func substCaseExpression(n *ast.CaseExpression, subst map[string]ast.Expression) ast.Expression {
	subj := substVarRefs(n.Subject, subst)
	els := substVarRefs(n.ElseExpr, subst)
	changed := subj != n.Subject || els != n.ElseExpr
	alts := make([]*ast.CaseAlternative, len(n.Alternatives))
	for i, alt := range n.Alternatives {
		alts[i] = alt
		if alt == nil {
			continue
		}
		cond := substVarRefs(alt.Condition, subst)
		cons := substVarRefs(alt.Consequent, subst)
		if cond != alt.Condition || cons != alt.Consequent {
			cpAlt := *alt
			cpAlt.Condition = cond
			cpAlt.Consequent = cons
			alts[i] = &cpAlt
			changed = true
		}
	}
	if !changed {
		return n
	}
	cp := *n
	cp.Subject = subj
	cp.ElseExpr = els
	cp.Alternatives = alts
	return &cp
}

// substMapProjection is the *ast.MapProjection case of [substVarRefs].
func substMapProjection(n *ast.MapProjection, subst map[string]ast.Expression) ast.Expression {
	subj := substVarRefs(n.Subject, subst)
	changed := subj != n.Subject
	items := make([]*ast.MapProjectionItem, len(n.Items))
	for i, it := range n.Items {
		items[i] = it
		if it == nil || it.Value == nil {
			continue
		}
		val := substVarRefs(it.Value, subst)
		if val == it.Value {
			continue
		}
		cpIt := *it
		cpIt.Value = val
		// A variable selector (`m {q}`) takes its key from the variable's
		// name, which the replacement no longer carries.
		if v, isVar := it.Value.(*ast.Variable); isVar && cpIt.Key == "" {
			cpIt.Key = v.Name
		}
		items[i] = &cpIt
		changed = true
	}
	if !changed {
		return n
	}
	cp := *n
	cp.Subject = subj
	cp.Items = items
	return &cp
}

// substListComprehension is the *ast.ListComprehension case of [substVarRefs].
func substListComprehension(n *ast.ListComprehension, subst map[string]ast.Expression) ast.Expression {
	src := substVarRefs(n.Source, subst)
	inner, renamed := substScoped(subst, n.Variable)
	pred := substVarRefs(n.Predicate, inner)
	proj := substVarRefs(n.Projection, inner)
	if src == n.Source && pred == n.Predicate && proj == n.Projection && renamed == n.Variable {
		return n
	}
	cp := *n
	cp.Source = src
	cp.Predicate = pred
	cp.Projection = proj
	cp.Variable = renamed
	return &cp
}

// substReduceExpr is the *ast.ReduceExpr case of [substVarRefs].
func substReduceExpr(n *ast.ReduceExpr, subst map[string]ast.Expression) ast.Expression {
	init := substVarRefs(n.Init, subst)
	src := substVarRefs(n.Source, subst)
	inner, acc := substScoped(subst, n.AccVar)
	inner, elem := substScoped(inner, n.ElemVar)
	proj := substVarRefs(n.Projection, inner)
	if init == n.Init && src == n.Source && proj == n.Projection && acc == n.AccVar && elem == n.ElemVar {
		return n
	}
	cp := *n
	cp.Init = init
	cp.Source = src
	cp.Projection = proj
	cp.AccVar = acc
	cp.ElemVar = elem
	return &cp
}

// substExprList applies [substVarRefs] to every element of es. It returns es
// itself, and false, when no element changed.
func substExprList(es []ast.Expression, subst map[string]ast.Expression) ([]ast.Expression, bool) {
	var out []ast.Expression
	for i, x := range es {
		nx := substVarRefs(x, subst)
		if nx != x && out == nil {
			out = make([]ast.Expression, len(es))
			copy(out, es[:i])
		}
		if out != nil {
			out[i] = nx
		}
	}
	if out == nil {
		return es, false
	}
	return out, true
}

// substScoped returns the substitution to apply inside the body of an
// expression that binds the local variable local, and the name that variable
// takes there.
//
// The local variable shadows an alias of its own name, so that entry is
// removed. When a remaining replacement names local — `WITH x.k AS q WHERE
// [x IN [1] | q] …` puts `x.k` inside a body that binds x — the outer x would
// be captured, so the local variable is renamed to a synthetic name, which no
// user variable can take (see [IsSyntheticVar]), and its references in the body
// are substituted with the new name. An empty local binds nothing and leaves
// subst unchanged.
func substScoped(subst map[string]ast.Expression, local string) (map[string]ast.Expression, string) {
	if local == "" || len(subst) == 0 {
		return subst, local
	}
	_, shadows := subst[local]
	captures := false
	isLocal := func(name string) bool { return name == local }
	for name, repl := range subst {
		if name != local && referencesOuterVar(repl, isLocal) {
			captures = true
			break
		}
	}
	if !shadows && !captures {
		return subst, local
	}
	inner := make(map[string]ast.Expression, len(subst))
	for name, repl := range subst {
		if name != local {
			inner[name] = repl
		}
	}
	if !captures {
		return inner, local
	}
	fresh := anonVarPrefix + "with_where_" + local
	inner[local] = &ast.Variable{Name: fresh}
	return inner, fresh
}

// orderByOverProjection returns the projection the ORDER BY of a RETURN or WITH must
// be planned from: proj itself when no sort key reads a projected expression, otherwise
// a shallow copy whose OrderBy keys read the projection's output columns.
//
// # Why (rmp #3314, #3868)
//
// The Sort runs over the projected row, which holds the projected columns only: a
// pre-projection variable has no slot there, unless a hidden column carries it
// ([appendOrderByPassthrough]). openCypher
// still lets a sort key reuse a projected expression, as the whole key or as a
// part of a larger one (TCK ReturnOrderBy6 [3] `RETURN me.age AS age,
// count(you.age) AS cnt ORDER BY me.age + count(you.age)`; WithOrderBy2 [23]
// `WITH a.name AS name, count(*) AS cnt ORDER BY a.name + 'C'`; WithOrderBy2
// [24] `WITH DISTINCT a.name AS name ORDER BY a.name`). Every such
// sub-expression is therefore replaced by a reference to its column, in every
// expression form a key can take. A part left unreplaced read a variable the
// collapse removed and evaluated to NULL, so `RETURN a.k AS r, count(*) ORDER BY
// CASE a.k WHEN 'b' THEN 0 ELSE 1 END` was accepted and silently left
// unsorted. The semantic analyser rejects every key that still reads a removed
// variable once these parts are discounted (ReturnOrderBy2 [13], ReturnOrderBy6
// [4]).
//
// The AST is never mutated: a projection can be translated concurrently, once
// per execution of the subquery that holds it (rmp #2508).
func orderByOverProjection(proj *ast.Projection) *ast.Projection {
	if proj == nil || len(proj.OrderBy) == 0 {
		return proj
	}
	cols, parts := projectedColumns(proj)
	if cols.empty() {
		return proj
	}
	var keys []*ast.SortItem
	for i, s := range proj.OrderBy {
		if s == nil || s.Expr == nil {
			continue
		}
		e := readColumns(s.Expr, cols, parts)
		if e == s.Expr {
			continue
		}
		if keys == nil {
			keys = make([]*ast.SortItem, len(proj.OrderBy))
			copy(keys, proj.OrderBy)
		}
		cp := *s
		cp.Expr = e
		keys[i] = &cp
	}
	if keys == nil {
		return proj
	}
	cp := *proj
	cp.OrderBy = keys
	return &cp
}

// projectedColumn is one entry of a [columnSubst]: the projected expression
// and the name of the output column that carries its value.
type projectedColumn struct {
	expr ast.Expression
	name string
}

// columnSubst holds the columns of projected expressions. An expression is found by its
// structure, never by its text: the variable `n.k` in backticks and the property n.k are written
// alike.
//
// A copy made by [columnSubst.without] or [columnSubst.withoutColumn] shares the entries and only
// notes which it hides: an expression with a list of comprehensions asks for one copy for each
// (rmp #4131). A columnSubst is not safe for concurrent use.
type columnSubst struct {
	t      *columnTable
	hidden *hiddenColumns
}

// columnTable is the entries that the copies of a [columnSubst] share.
type columnTable struct {
	byHash map[uint64][]projectedColumn
	byName map[string][]projectedColumn
	hashes map[ast.Expression]uint64 // of the expressions with parts, for [columnTable.hash]
}

// hiddenColumns is one step of the restriction of a [columnSubst]: the entries that read one of
// locals, or the column of the given name.
type hiddenColumns struct {
	outer  *hiddenColumns
	locals map[string]struct{}
	column string
}

func newColumnSubst(n int) columnSubst {
	return columnSubst{t: &columnTable{
		byHash: make(map[uint64][]projectedColumn, n),
		byName: make(map[string][]projectedColumn, n),
		hashes: map[ast.Expression]uint64{},
	}}
}

// empty reports whether no entry was added.
func (c columnSubst) empty() bool { return c.t == nil || len(c.t.byHash) == 0 }

// add records that column name holds the value of e. The first column of an expression
// stays, and a variable under its own name needs no entry.
func (c columnSubst) add(e ast.Expression, name string) {
	if v, ok := e.(*ast.Variable); ok && v.Name == name {
		return
	}
	if _, dup := c.column(e); !dup {
		h, col := c.t.hash(e), projectedColumn{expr: e, name: name}
		c.t.byHash[h] = append(c.t.byHash[h], col)
		c.t.byName[name] = append(c.t.byName[name], col)
	}
}

// column returns the name of the column that holds the value of e.
func (c columnSubst) column(e ast.Expression) (string, bool) {
	for _, col := range c.t.byHash[c.t.hash(e)] {
		if sameExpr(reflect.ValueOf(col.expr), reflect.ValueOf(e)) && c.shows(col) {
			return col.name, true
		}
	}
	return "", false
}

// shows reports whether c does not hide col.
func (c columnSubst) shows(col projectedColumn) bool {
	for h := c.hidden; h != nil; h = h.outer {
		if h.locals == nil {
			if col.name == h.column {
				return false
			}
		} else if referencesOuterVar(col.expr, func(name string) bool { _, ok := h.locals[name]; return ok }) {
			return false
		}
	}
	return true
}

var positionType = reflect.TypeFor[ast.Position]()

// sameExpr reports whether two syntax trees are equal, wherever they stand in the
// source.
func sameExpr(a, b reflect.Value) bool {
	if a.IsValid() != b.IsValid() {
		return false
	}
	if !a.IsValid() {
		return true
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Interface:
		return a.IsNil() == b.IsNil() && (a.IsNil() || sameExpr(a.Elem(), b.Elem()))
	case reflect.Struct:
		if a.Type() == positionType {
			return true
		}
		for i := range a.NumField() {
			if !sameExpr(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice:
		if a.Len() != b.Len() {
			return false
		}
		for i := range a.Len() {
			if !sameExpr(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	default:
		return a.Equal(b)
	}
}

// projectedColumns returns the columns an expression above proj can read: cols is for the
// whole expression and parts for a part of it ([readColumns]).
//
// Above the projection a name is first of all an alias. In `RETURN a AS b, b AS a ORDER
// BY a` the key is the column a, so neither holds a renamed variable whose name another
// column has. An expression that is no lone variable is recognised as a whole whatever
// its variables are called above: `RETURN n.k AS n ORDER BY n.k` sorts by the column. A
// part of a larger one is not when an alias has the name of one of its variables: the
// `-a` of `RETURN -a AS a ORDER BY abs(-a)` negates the column.
func projectedColumns(proj *ast.Projection) (cols, parts columnSubst) {
	aliases := make(map[string]struct{}, len(proj.Items))
	for _, it := range proj.Items {
		if it == nil || it.Expr == nil {
			continue
		}
		name := projectionColumnName(it)
		if v, ok := it.Expr.(*ast.Variable); !ok || v.Name != name {
			aliases[name] = struct{}{}
		}
	}
	cols = newColumnSubst(len(proj.Items))
	for _, it := range proj.Items {
		if it == nil || it.Expr == nil {
			continue
		}
		if v, ok := it.Expr.(*ast.Variable); ok {
			if _, hidden := aliases[v.Name]; hidden {
				continue
			}
		}
		cols.add(it.Expr, projectionColumnName(it))
	}
	return cols, cols.without(aliases)
}

// readColumns returns e, which stands above a projection, with the projected expressions
// it repeats read from their columns ([projectedColumns]).
func readColumns(e ast.Expression, cols, parts columnSubst) ast.Expression {
	if name, ok := cols.column(e); ok {
		return &ast.Variable{Name: name}
	}
	return parts.subst(e)
}

// targets reports whether name is the column of some entry.
func (c columnSubst) targets(name string) bool {
	return c.t != nil && slices.ContainsFunc(c.t.byName[name], c.shows)
}

// without returns the entries whose expression does not read any of locals:
// inside an expression that binds locals, such an expression names the local
// variable, not the projected one.
func (c columnSubst) without(locals map[string]struct{}) columnSubst {
	if len(locals) == 0 {
		return c
	}
	return columnSubst{t: c.t, hidden: &hiddenColumns{outer: c.hidden, locals: locals}}
}

// withoutColumn returns the entries whose column is not name.
func (c columnSubst) withoutColumn(name string) columnSubst {
	return columnSubst{t: c.t, hidden: &hiddenColumns{outer: c.hidden, column: name}}
}

// patternNames reports whether a pattern or a subquery in e names the variable name.
func patternNames(e ast.Expression, name string) bool {
	for n := range ast.Walk(e) {
		switch n.(type) {
		case *ast.PathPattern, *ast.PatternComprehension, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
			for m := range mentionedNames(n) {
				if m == name {
					return true
				}
			}
		}
	}
	return false
}

// subst returns a copy of e in which every sub-expression that has a column
// in c is replaced by a reference to it. Nodes are rebuilt only along a
// path that holds a replacement.
//
// A list comprehension, quantifier or reduce binds local variables. An entry
// that reads one is dropped inside the body ([columnSubst.without]); when a
// column carries the name of a local variable, the local variable is renamed
// in the body first ([columnSubst.scoped]) so the column reference is not
// captured. The pattern of a pattern comprehension and the body of a pattern
// predicate or an EXISTS / COUNT / COLLECT subquery are left as they are: a
// pattern names graph elements, which an expression cannot stand in for.
func (c columnSubst) subst(e ast.Expression) ast.Expression { // case-per-AST-node dispatch
	if e == nil || c.empty() {
		return e
	}
	if name, ok := c.column(e); ok {
		return &ast.Variable{Name: name}
	}
	switch n := e.(type) {
	case *ast.BinaryOp:
		l, r := c.subst(n.Left), c.subst(n.Right)
		if l == n.Left && r == n.Right {
			return n
		}
		cp := *n
		cp.Left, cp.Right = l, r
		return &cp
	case *ast.UnaryOp:
		op := c.subst(n.Operand)
		if op == n.Operand {
			return n
		}
		cp := *n
		cp.Operand = op
		return &cp
	case *ast.Property:
		rec := c.subst(n.Receiver)
		if rec == n.Receiver {
			return n
		}
		cp := *n
		cp.Receiver = rec
		return &cp
	case *ast.LabelPredicate:
		rec := c.subst(n.Receiver)
		if rec == n.Receiver {
			return n
		}
		cp := *n
		cp.Receiver = rec
		return &cp
	case *ast.FunctionInvocation:
		args, changed := c.substList(n.Args)
		if !changed {
			return n
		}
		cp := *n
		cp.Args = args
		return &cp
	case *ast.SubscriptExpr:
		ex, idx := c.subst(n.Expr), c.subst(n.Index)
		if ex == n.Expr && idx == n.Index {
			return n
		}
		cp := *n
		cp.Expr, cp.Index = ex, idx
		return &cp
	case *ast.SliceExpr:
		ex, from, to := c.subst(n.Expr), c.subst(n.From), c.subst(n.To)
		if ex == n.Expr && from == n.From && to == n.To {
			return n
		}
		cp := *n
		cp.Expr, cp.From, cp.To = ex, from, to
		return &cp
	case *ast.ListLiteral:
		elems, changed := c.substList(n.Elements)
		if !changed {
			return n
		}
		cp := *n
		cp.Elements = elems
		return &cp
	case *ast.MapLiteral:
		vals, changed := c.substList(n.Values)
		if !changed {
			return n
		}
		cp := *n
		cp.Values = vals
		return &cp
	case *ast.CaseExpression:
		return c.substCase(n)
	case *ast.MapProjection:
		return c.substMapProjection(n)
	case *ast.ListComprehension:
		return c.substListComprehension(n)
	case *ast.ReduceExpr:
		return c.substReduce(n)
	case *ast.PatternComprehension:
		return c.substPatternComprehension(n)
	}
	return e
}

// substList applies [columnSubst.subst] to every element of es. It returns es
// itself, and false, when no element changed.
func (c columnSubst) substList(es []ast.Expression) ([]ast.Expression, bool) {
	var out []ast.Expression
	for i, x := range es {
		nx := c.subst(x)
		if nx != x && out == nil {
			out = make([]ast.Expression, len(es))
			copy(out, es[:i])
		}
		if out != nil {
			out[i] = nx
		}
	}
	if out == nil {
		return es, false
	}
	return out, true
}

// substCase is the *ast.CaseExpression case of [columnSubst.subst].
func (c columnSubst) substCase(n *ast.CaseExpression) ast.Expression {
	subj, els := c.subst(n.Subject), c.subst(n.ElseExpr)
	changed := subj != n.Subject || els != n.ElseExpr
	alts := make([]*ast.CaseAlternative, len(n.Alternatives))
	for i, alt := range n.Alternatives {
		alts[i] = alt
		if alt == nil {
			continue
		}
		cond, cons := c.subst(alt.Condition), c.subst(alt.Consequent)
		if cond != alt.Condition || cons != alt.Consequent {
			cpAlt := *alt
			cpAlt.Condition, cpAlt.Consequent = cond, cons
			alts[i] = &cpAlt
			changed = true
		}
	}
	if !changed {
		return n
	}
	cp := *n
	cp.Subject, cp.ElseExpr, cp.Alternatives = subj, els, alts
	return &cp
}

// substMapProjection is the *ast.MapProjection case of [columnSubst.subst].
func (c columnSubst) substMapProjection(n *ast.MapProjection) ast.Expression {
	subj := c.subst(n.Subject)
	changed := subj != n.Subject
	items := make([]*ast.MapProjectionItem, len(n.Items))
	for i, it := range n.Items {
		items[i] = it
		if it == nil || it.Value == nil {
			continue
		}
		val := c.subst(it.Value)
		if val == it.Value {
			continue
		}
		cpIt := *it
		cpIt.Value = val
		// A variable selector (`m {q}`) takes its key from the variable's
		// name, which the column reference no longer carries.
		if v, isVar := it.Value.(*ast.Variable); isVar && cpIt.Key == "" {
			cpIt.Key = v.Name
		}
		items[i] = &cpIt
		changed = true
	}
	if !changed {
		return n
	}
	cp := *n
	cp.Subject, cp.Items = subj, items
	return &cp
}

// scoped returns the substitution to apply inside the body of an expression
// that binds the local variable local, and the name local takes there. An
// entry reading local is dropped. A column named local would be captured by
// the local variable, so local is renamed to a synthetic name, which no user
// variable can take ([IsSyntheticVar]); the caller renames its references in
// the body with rename. A pattern in body that names local cannot be renamed: local then
// keeps its name, and the expressions of the column of that name are not replaced.
func (c columnSubst) scoped(local string, body ...ast.Expression) (inner columnSubst, renamed string, rename map[string]ast.Expression) {
	if local == "" {
		return c, local, nil
	}
	if c.targets(local) && slices.ContainsFunc(body, func(e ast.Expression) bool { return patternNames(e, local) }) {
		return c.without(map[string]struct{}{local: {}}).withoutColumn(local), local, nil
	}
	if c.targets(local) {
		fresh := anonVarPrefix + "order_by_" + local
		return c, fresh, map[string]ast.Expression{local: &ast.Variable{Name: fresh}}
	}
	return c.without(map[string]struct{}{local: {}}), local, nil
}

// substListComprehension is the *ast.ListComprehension case of
// [columnSubst.subst]; it also covers the quantifiers, whose argument is a
// list comprehension.
func (c columnSubst) substListComprehension(n *ast.ListComprehension) ast.Expression {
	src := c.subst(n.Source)
	inner, local, rename := c.scoped(n.Variable, n.Predicate, n.Projection)
	pred, proj := n.Predicate, n.Projection
	if rename != nil {
		pred, proj = substVarRefs(pred, rename), substVarRefs(proj, rename)
	}
	pred, proj = inner.subst(pred), inner.subst(proj)
	if src == n.Source && pred == n.Predicate && proj == n.Projection && local == n.Variable {
		return n
	}
	cp := *n
	cp.Source, cp.Predicate, cp.Projection, cp.Variable = src, pred, proj, local
	return &cp
}

// substReduce is the *ast.ReduceExpr case of [columnSubst.subst].
func (c columnSubst) substReduce(n *ast.ReduceExpr) ast.Expression {
	init, src := c.subst(n.Init), c.subst(n.Source)
	inner, acc, renameAcc := c.scoped(n.AccVar, n.Projection)
	inner, elem, renameElem := inner.scoped(n.ElemVar, n.Projection)
	proj := n.Projection
	if renameAcc != nil {
		proj = substVarRefs(proj, renameAcc)
	}
	if renameElem != nil {
		proj = substVarRefs(proj, renameElem)
	}
	proj = inner.subst(proj)
	if init == n.Init && src == n.Source && proj == n.Projection && acc == n.AccVar && elem == n.ElemVar {
		return n
	}
	cp := *n
	cp.Init, cp.Source, cp.Projection, cp.AccVar, cp.ElemVar = init, src, proj, acc, elem
	return &cp
}

// substPatternComprehension is the *ast.PatternComprehension case of
// [columnSubst.subst]. Its pattern is kept; its WHERE and projection are
// rewritten, with every variable the pattern names treated as local. Renaming
// a pattern variable is out of reach of an expression rewrite, so when a column
// carries the name of one, the comprehension is left as it is.
func (c columnSubst) substPatternComprehension(n *ast.PatternComprehension) ast.Expression {
	locals := map[string]struct{}{}
	if n.Variable != nil {
		locals[*n.Variable] = struct{}{}
	}
	if n.Pattern != nil {
		for m := range ast.Walk(n.Pattern) {
			switch v := m.(type) {
			case *ast.NodePattern:
				if v.Variable != nil {
					locals[*v.Variable] = struct{}{}
				}
			case *ast.RelationshipPattern:
				if v.Variable != nil {
					locals[*v.Variable] = struct{}{}
				}
			}
		}
	}
	for name := range locals {
		if c.targets(name) {
			return n
		}
	}
	inner := c.without(locals)
	pred, proj := inner.subst(n.Predicate), inner.subst(n.Projection)
	if pred == n.Predicate && proj == n.Projection {
		return n
	}
	cp := *n
	cp.Predicate, cp.Projection = pred, proj
	return &cp
}

// appendOrderByPassthrough scans proj.OrderBy for Variable references that
// are in scope BEFORE this projection (preVars) but not already among the
// projection items. For each such variable it appends a passthrough
// ProjectionItem so the variable survives the projection's schema reset
// and the downstream Sort can resolve it. Aggregating WITHs and DISTINCT
// projections skip this augmentation because their output schema is
// strictly defined by the aggregation contract / DISTINCT contract.
//
// It returns the items and the projection whose sort keys read them.
func appendOrderByPassthrough(items []ProjectionItem, proj *ast.Projection, pre nameView, hoistKeys bool) ([]ProjectionItem, *ast.Projection) {
	if proj == nil || len(proj.OrderBy) == 0 || proj.Distinct {
		return items, proj
	}
	itemNames := make(map[string]struct{}, len(items))
	for _, it := range items {
		itemNames[it.Name] = struct{}{}
	}
	// HOIST THE KEY INSTEAD OF THE ENTITY (rmp #2662). A key of the shape
	// `var.prop` is projected as its OWN hidden column, which the key then names, so
	// the entity never has to survive the projection at all. Everything else keeps
	// the entity passthrough below. See [hoistableSortKeyItem] for the conditions and
	// for why they are what they are.
	//
	// hoisted is separate from itemNames on purpose: itemNames is what
	// collectOrderByVars consults to decide whether a VARIABLE still needs a
	// passthrough, and a hoisted key column is not a variable binding.
	hoisted := make(map[string]struct{}, len(proj.OrderBy))
	keys := slices.Clone(proj.OrderBy)
	var added nameView
	for i, s := range proj.OrderBy {
		if s == nil {
			continue
		}
		it, ok := hoistableSortKeyItem(s.Expr, pre, itemNames, hoistKeys)
		if !ok {
			collectOrderByVars(s.Expr, pre, itemNames, &added)
			continue
		}
		if _, dup := hoisted[it.Name]; !dup {
			items = append(items, it)
			hoisted[it.Name] = struct{}{}
		}
		cp := *s
		cp.Expr = &ast.Variable{Name: it.Name}
		keys[i] = &cp
	}
	for _, v := range added.slice() {
		items = append(items, ProjectionItem{
			Name:       v,
			Expression: v,
			Expr:       &ast.Variable{Name: v},
			Hidden:     true, // ORDER-BY passthrough; excluded from output cols (#1805)
		})
	}
	if len(hoisted) == 0 {
		return items, proj
	}
	cp := *proj
	cp.OrderBy = keys
	return items, &cp
}

// appendWherePassthrough appends to items a hidden passthrough of every variable of
// pre that the WHERE predicate pred reads and items does not carry (rmp #3835).
func appendWherePassthrough(items []ProjectionItem, pred ast.Expression, pre nameView) []ProjectionItem {
	itemNames := make(map[string]struct{}, len(items))
	for _, it := range items {
		itemNames[it.Name] = struct{}{}
	}
	var added nameView
	collectOrderByVars(pred, pre, itemNames, &added)
	for _, v := range added.slice() {
		items = append(items, ProjectionItem{Name: v, Expression: v, Expr: &ast.Variable{Name: v}, Hidden: true})
	}
	return items
}

// hoistableSortKeyItem returns the hidden [ProjectionItem] that carries the
// VALUE of sort key e, and whether e may be hoisted into one at all.
//
// # Why (rmp #2662)
//
// The entity passthrough [appendOrderByPassthrough] adds is what forces the
// projection to ship the whole node. `MATCH (p:Person) RETURN p.firstName ORDER
// BY p.salary` projects a hidden `p`, and the projection's node-variable fast
// path turns that column into a full [expr.NodeValue] — labels and the ENTIRE
// property bag — once per row, purely so the sort-key evaluator above it can
// read one integer back out. Measured on the 120 000-node audit fixture at
// MemProfileRate=1, that path was 840 001 allocated objects, 7.00 per row, on a
// query that ships ten.
//
// Projecting the key itself removes the reason to carry the entity: the sort key
// becomes a reference to the column (case 1 of the physical builder's irSortKeys), so there is no per-row key evaluation either. It is the shape
// PostgreSQL has always planned — a non-output ORDER BY expression becomes a
// resjunk target-list entry, computed once per row with the rest of the
// projection and stripped before the rows reach the client — and the shape
// Neo4j's slotted runtime depends on, its comparators reading an ordered slot
// rather than evaluating an expression.
//
// # Why ONLY `var.prop`
//
// Restricting the hoist to a property read off a bare variable keeps the change to
// the shape the defect is about, and every remaining shape keeps the entity
// passthrough. Where the key is evaluated does not show: an error of it ends the
// statement in the projection as it does in the sort (rmp #3916).
//
// # The conditions
//
//   - e is `variable.key` with a BARE variable receiver. A receiver that is
//     itself an expression may not be row-local in the pre-projection scope.
//   - The receiver is in scope BEFORE this projection (pre). Otherwise it is
//     an alias, which the post-projection row already carries and which
//     irSortKeys resolves by name today.
//   - The receiver is NOT one of the projection's own output names. `RETURN
//     p.firstName AS p ORDER BY p.salary` reads `p.salary` off the ALIAS, and
//     hoisting would silently re-point it at the pre-projection node.
//   - The rendered name collides with nothing: not with an item name, whose column
//     it would replace, and not with a pre-projection variable that a passthrough
//     may still add.
func hoistableSortKeyItem(e ast.Expression, pre nameView, itemNames map[string]struct{}, hoistKeys bool) (ProjectionItem, bool) {
	if !hoistKeys {
		return ProjectionItem{}, false
	}
	if sortseam.KeyHoistDisabled() {
		// The differential arm: keep the entity passthrough so a test can compare
		// the two plans on ONE query in ONE binary. Read at translate time, so the
		// arm is fixed when the plan is cached; see [sortseam.SetKeyHoistDisabled].
		return ProjectionItem{}, false
	}
	prop, ok := e.(*ast.Property)
	if !ok {
		return ProjectionItem{}, false
	}
	recv, ok := prop.Receiver.(*ast.Variable)
	if !ok {
		return ProjectionItem{}, false
	}
	if !pre.has(recv.Name) {
		return ProjectionItem{}, false
	}
	if _, shadowed := itemNames[recv.Name]; shadowed {
		return ProjectionItem{}, false
	}
	name := prop.String()
	if _, taken := itemNames[name]; taken {
		return ProjectionItem{}, false
	}
	if pre.has(name) {
		return ProjectionItem{}, false
	}
	return ProjectionItem{
		Expr:       prop,
		Name:       name,
		Expression: name,
		Hidden:     true, // ORDER-BY key column; excluded from output cols (#1805)
	}, true
}

// collectOrderByVars walks the expression and appends to *out every variable
// name that exists in pre but not in itemNames, deduplicated. Helper for
// appendOrderByPassthrough.
//
// The walk covers every expression form, including the ones that open a
// nested scope: list comprehensions and quantifiers, reduce, pattern
// comprehensions, pattern predicates, map projections and the EXISTS / COUNT /
// COLLECT subqueries. A variable those forms read from the enclosing row needs
// the same passthrough as a bare reference; missing one evaluates the key over
// a row without the variable, so every row sorts as NULL and the ORDER BY is
// silently ignored (rmp #3312). The variables a comprehension or reduce binds
// itself are local and are not collected.
func collectOrderByVars(e ast.Expression, pre nameView, itemNames map[string]struct{}, out *nameView) {
	c := orderByVarCollector{pre: pre, itemNames: itemNames, out: out}
	c.expr(e)
}

// orderByVarCollector carries the state of one collectOrderByVars walk.
// shadow counts, per name, the enclosing comprehension or reduce scopes that
// bind it locally; a shadowed name does not refer to the pre-projection row.
type orderByVarCollector struct {
	pre       nameView
	itemNames map[string]struct{}
	out       *nameView
	shadow    map[string]int
}

// name records a reference to variable v when it resolves to a pre-projection
// variable the projection does not already carry.
func (c *orderByVarCollector) name(v string) {
	if c.shadow[v] > 0 {
		return
	}
	if !c.pre.has(v) {
		return
	}
	if _, exists := c.itemNames[v]; exists {
		return
	}
	*c.out = c.out.with(v)
}

// bind opens a local scope for names; the returned function closes it.
func (c *orderByVarCollector) bind(names ...string) func() {
	if c.shadow == nil {
		c.shadow = make(map[string]int, len(names))
	}
	for _, v := range names {
		c.shadow[v]++
	}
	return func() {
		for _, v := range names {
			c.shadow[v]--
		}
	}
}

// optName records the optional pattern variable v.
func (c *orderByVarCollector) optName(v *string) {
	if v != nil {
		c.name(*v)
	}
}

// path records every variable of a path pattern and walks its property maps.
// A pattern variable that names a pre-projection variable refers to it; any
// other pattern variable is new and never in pre.
func (c *orderByVarCollector) path(p *ast.PathPattern) {
	if p == nil {
		return
	}
	c.optName(p.Variable)
	for step := p.Head; step != nil; step = step.Next {
		if r := step.Relationship; r != nil {
			c.optName(r.Variable)
			c.expr(r.Properties)
		}
		if n := step.Node; n != nil {
			c.optName(n.Variable)
			c.expr(n.Properties)
		}
	}
}

// subtree records every variable and pattern variable under root. It is the
// conservative walk for the subquery forms, whose inner clauses may rebind
// names: a name it collects in excess costs one hidden column and never
// changes a result, whereas a missed one does.
func (c *orderByVarCollector) subtree(root ast.Node) {
	for n := range ast.Walk(root) {
		switch v := n.(type) {
		case *ast.Variable:
			c.name(v.Name)
		case *ast.NodePattern:
			c.optName(v.Variable)
		case *ast.RelationshipPattern:
			c.optName(v.Variable)
		case *ast.PathPattern:
			c.optName(v.Variable)
		}
	}
}

func (c *orderByVarCollector) expr(e ast.Expression) {
	if e == nil {
		return
	}
	switch n := e.(type) {
	case *ast.Variable:
		c.name(n.Name)
	case *ast.Property:
		c.expr(n.Receiver)
	case *ast.LabelPredicate:
		c.expr(n.Receiver)
	case *ast.BinaryOp:
		c.expr(n.Left)
		c.expr(n.Right)
	case *ast.UnaryOp:
		c.expr(n.Operand)
	case *ast.FunctionInvocation:
		for _, a := range n.Args {
			c.expr(a)
		}
	case *ast.SubscriptExpr:
		c.expr(n.Expr)
		c.expr(n.Index)
	case *ast.SliceExpr:
		c.expr(n.Expr)
		c.expr(n.From)
		c.expr(n.To)
	case *ast.CaseExpression:
		c.expr(n.Subject)
		for _, alt := range n.Alternatives {
			c.expr(alt.Condition)
			c.expr(alt.Consequent)
		}
		c.expr(n.ElseExpr)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			c.expr(el)
		}
	case *ast.MapLiteral:
		for _, v := range n.Values {
			c.expr(v)
		}
	case *ast.MapProjection:
		c.expr(n.Subject)
		for _, it := range n.Items {
			if it != nil {
				c.expr(it.Value)
			}
		}
	case *ast.ListComprehension:
		// Quantifiers (any/all/none/single) reach here as the argument of a
		// FunctionInvocation.
		c.expr(n.Source)
		unbind := c.bind(n.Variable)
		c.expr(n.Predicate)
		c.expr(n.Projection)
		unbind()
	case *ast.ReduceExpr:
		c.expr(n.Init)
		c.expr(n.Source)
		unbind := c.bind(n.AccVar, n.ElemVar)
		c.expr(n.Projection)
		unbind()
	case *ast.PatternComprehension:
		c.path(n.Pattern)
		unbind := func() {}
		if n.Variable != nil {
			unbind = c.bind(*n.Variable)
		}
		c.expr(n.Predicate)
		c.expr(n.Projection)
		unbind()
	case *ast.PathPattern:
		c.path(n)
	case *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
		c.subtree(n)
	}
}

// applyProjectionTail wraps plan with the DISTINCT / ORDER BY / SKIP /
// LIMIT operators declared on proj. The canonical openCypher evaluation
// order is DISTINCT → ORDER BY → SKIP → LIMIT, so the plan tree is built
// from the inside out in exactly that order.
//
// # The fusion (#2509)
//
// ORDER BY … SKIP s LIMIT k plans as Skip(s) over Top(s+k): the bounded operator
// retains only the rows the page can possibly need, and the Skip above it
// discards the leading s. That is Neo4j's shape
// (LogicalPlanProducer.planSkipAndLimit), chosen over folding the offset INTO the
// operator because it keeps EXPLAIN showing both clauses as operators.
//
// It fuses for LITERAL and PARAMETERISED bounds alike. The literal-only
// restriction that preceded this was backwards: StripLiterals clears the
// hoistable flag at SKIP/LIMIT, so LIMIT 10/20/30 occupy three plan-cache entries
// while LIMIT $m occupies one — the spelling the engine's own documentation
// recommends was exactly the spelling that lost the fusion.
//
// Two conditions refuse the fusion, both of them soundness rather than cost:
//
//   - a NON-DETERMINISTIC bound expression. The fused shape evaluates s twice —
//     once inside the Top bound and once in the Skip above it — so a SKIP
//     toInteger(rand()*10) would skip a different number of rows than it
//     reserved. [ExprIsDeterministic] is the gate.
//   - s+k OVERFLOWING int64 for literal bounds. Saturating would silently drop
//     the LIMIT, and Neo4j's Math.addExact would THROW where this engine's
//     contract ("SKIP past the end") says a
//     SKIP beyond the input returns zero rows and no error. Refusing to fuse
//     leaves Sort → Skip → Limit, which returns those zero rows.
//
// There is deliberately NO plan-time crossover guard on n against the input
// cardinality: neither reference engine attempts one, and this function has no
// statistics to attempt it with. [exec.Top] decides it at run time by
// accumulating to 2n before it builds a heap, as PostgreSQL does.
func applyProjectionTail(plan LogicalPlan, proj *ast.Projection) LogicalPlan {
	if proj == nil {
		return plan
	}
	if proj.Distinct {
		plan = NewDistinct(plan)
	}
	if len(proj.OrderBy) > 0 {
		sortItems := make([]SortItem, len(proj.OrderBy))
		for i, s := range proj.OrderBy {
			sortItems[i] = SortItem{Expression: s.Expr.String(), Expr: s.Expr, Descending: s.Descending}
		}
		if bound, ok := fusibleTopBound(proj); ok {
			plan = NewTopWithBound(sortItems, bound, plan)
			// The Skip is still emitted, above the Top, so the page starts
			// where the caller asked. The Limit is NOT: the Top bound already
			// carries it.
			if proj.Skip != nil {
				plan = newSkipFrom(proj.Skip, plan)
			}
			return plan
		}
		plan = NewSort(sortItems, plan)
	}
	if proj.Skip != nil {
		plan = newSkipFrom(proj.Skip, plan)
	}
	// LIMIT alone (no ORDER BY), or a LIMIT whose fusion was refused above.
	if proj.Limit != nil {
		plan = newLimitFrom(proj.Limit, plan)
	}
	return plan
}

// newSkipFrom builds a Skip from a SKIP expression, using the literal form when
// the expression is a literal integer and deferring resolution otherwise.
func newSkipFrom(e ast.Expression, child LogicalPlan) LogicalPlan {
	if v, err := intExpr(e); err == nil {
		return NewSkip(v, child)
	}
	// A parameter or another expression: defer resolution to the physical
	// builder so a float-typed parameter surfaces as the documented
	// InvalidArgumentType at runtime rather than at plan time.
	return NewSkipExpr(e, child)
}

// newLimitFrom is [newSkipFrom] for a LIMIT expression.
func newLimitFrom(e ast.Expression, child LogicalPlan) LogicalPlan {
	if v, err := intExpr(e); err == nil {
		return NewLimit(v, child)
	}
	return NewLimitExpr(e, child)
}

// fusibleTopBound reports the fused Top bound for proj's SKIP/LIMIT pair, and
// whether the fusion may be applied at all. It is called only when proj carries
// an ORDER BY.
func fusibleTopBound(proj *ast.Projection) (TopBound, bool) {
	if proj.Limit == nil {
		return TopBound{}, false // ORDER BY with no LIMIT is an unbounded Sort
	}
	if !ExprIsDeterministic(proj.Limit) || !ExprIsDeterministic(proj.Skip) {
		return TopBound{}, false
	}

	var b TopBound
	limLit, limIsLit := int64(0), false
	if v, err := intExpr(proj.Limit); err == nil {
		b.Limit, limLit, limIsLit = v, v, true
	} else {
		b.LimitExpr = proj.Limit
	}
	if proj.Skip == nil {
		return b, true
	}
	if v, err := intExpr(proj.Skip); err == nil {
		b.Offset = v
		if limIsLit && v > math.MaxInt64-limLit {
			// s+k does not fit. See the doc comment: fall back to
			// Sort → Skip → Limit rather than saturate or throw.
			return TopBound{}, false
		}
		return b, true
	}
	b.OffsetExpr = proj.Skip
	return b, true
}
