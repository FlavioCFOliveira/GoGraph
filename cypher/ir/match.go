package ir

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// buildPropertySelection wraps child with Selection operator(s) for inline node
// property predicates. When props is a *ast.MapLiteral the individual key-value
// pairs are converted to BinaryOp equality expressions so that the downstream
// physical builder can pattern-match them for index-seek rewrites.
//
// Single key:
//
//	{name: 'Alice'}  →  NewSelectionExpr("(n.name = 'Alice')", BinaryOp{…}, child)
//
// Multiple keys produce a chain of SelectionExpr nodes, innermost first. Those beyond the first
// [manyKeys] share one SelectionExpr on top of the chain: the physical builder looks at every
// Selection of a chain from each of them, which took time and memory with the square of the
// number of keys (rmp #4131).
//
// # The non-MapLiteral fallback, and why it is safe
//
// A Selection built with [NewSelection] carries no parsed predicate, and the
// executor's fallback for that is a PASS-THROUGH STUB: every row survives. That
// is the exact mechanism behind the silently-dropped inline WHERE in
// pattern_comprehension.go (rmp #2272), so the same shape here deserves an
// explicit answer rather than an assumption.
//
// It is not reachable with a wrong answer. The only two forms the grammar
// admits for an inline property map are a map literal, handled below, and a
// parameter — and semantic analysis rejects a parameter in this position
// outright ("operator \"node properties\" expects Boolean operands, got
// parameter as full predicate literal"), so no plan is ever built for it. The
// remaining case that reaches this line is an EMPTY map literal, `(n {})`,
// where matching every row is the correct answer rather than a stub's accident.
//
// TestBuildPropertySelection_ParameterIsRejectedBySema pins that reasoning: if
// semantic analysis is ever relaxed to admit a parameter here, it fails, and
// this fallback must be given a real predicate before that change can land.
func buildPropertySelection(nodeVar string, props ast.Expression, child LogicalPlan) LogicalPlan {
	ml, ok := props.(*ast.MapLiteral)
	if !ok || len(ml.Keys) == 0 {
		// An empty map constrains nothing, so a pass-through Selection is the
		// correct plan. See the doc comment for why no other shape arrives here.
		return NewSelection(nodeVar+" "+props.String(), child)
	}

	plan := child
	// Apply innermost first (first key closest to the scan leaf), so that when
	// the physical builder walks Selection→child it sees the scan directly.
	few := min(manyKeys, len(ml.Keys))
	for i := range few {
		eq := keyEquals(nodeVar, ml.Keys[i], ml.Values[i])
		plan = NewSelectionExpr(eq.String(), eq, plan)
	}
	if few < len(ml.Keys) {
		rest := make([]ast.Expression, 0, len(ml.Keys)-few)
		for i := few; i < len(ml.Keys); i++ {
			rest = append(rest, keyEquals(nodeVar, ml.Keys[i], ml.Values[i]))
		}
		all := conjunction(rest)
		plan = NewSelectionExpr(all.String(), all, plan)
	}
	return plan
}

// manyKeys is the number of keys of an inline property map that get a predicate of their own.
const manyKeys = 32

// keyEquals returns `v.key = value`.
func keyEquals(v, key string, value ast.Expression) *ast.BinaryOp {
	return &ast.BinaryOp{
		Operator: "=",
		Left:     &ast.Property{Receiver: &ast.Variable{Name: v}, Key: key},
		Right:    value,
	}
}

// conjunction returns the AND of es, at least one: a chain to the left up to [manyKeys], as the
// parser builds it, and beyond a balanced tree, whose depth no list makes a danger.
func conjunction(es []ast.Expression) ast.Expression {
	if len(es) > manyKeys {
		half := len(es) / 2
		return &ast.BinaryOp{Operator: "AND", Left: conjunction(es[:half]), Right: conjunction(es[half:])}
	}
	out := es[0]
	for _, e := range es[1:] {
		out = &ast.BinaryOp{Operator: "AND", Left: out, Right: e}
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// MATCH / OPTIONAL MATCH translation
// ─────────────────────────────────────────────────────────────────────────────

// translateMatch converts a MATCH clause into a logical plan subtree.
//
// Algorithm:
//  1. Each comma-separated path in the pattern is translated independently,
//     starting from a nil child (it is a new scan root, not a continuation of
//     an existing plan).
//  2. If there are multiple paths, they are combined left-to-right into an
//     Apply chain, which implements Cartesian-product semantics: for every row
//     produced by the left side, the right side is re-evaluated with the outer
//     bindings injected via an Argument leaf.
//  3. If there is an existing child plan (the plan accumulated so far by
//     preceding reading clauses), it is prepended to the Apply chain so that
//     the MATCH is correlated to the preceding context.
//  4. Inline property predicates on node patterns become Selection operators
//     immediately above the scan/expand, which is the lowest legal position.
//  5. A WHERE predicate is lifted as a Selection on top of the entire pattern plan.
//
// optional=true emits OptionalExpand instead of Expand for relationship hops.
func (t *translator) translateMatch(m *ast.Match, child LogicalPlan, optional bool) (LogicalPlan, error) {
	plan, where, err := t.matchPattern(m.Pattern, wherePredicate(m.Where), child, optional)
	if err != nil {
		return nil, err
	}
	if where != nil {
		plan, err = t.translateExistsPredicate(where, plan)
		if err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// translateOptionalMatch converts an OPTIONAL MATCH clause into a plan.
//
// Semantics:
//   - When child is nil (OPTIONAL MATCH at the start of the query), each
//     relationship hop is built as OptionalExpand, which already preserves the
//     NULL-extended row when the per-hop expansion fails. The pattern's path
//     list is composed with the same shared-variable rules as MATCH.
//   - When child is non-nil, the OPTIONAL MATCH is correlated to the driving
//     subplan and must emit one NULL-extended row per outer row that fails to
//     match the entire pattern (including the leading node-scan, label, and
//     property predicates). This case is wrapped by an OptionalApply node;
//     the inner pattern uses regular Expand (not OptionalExpand) because the
//     outer OptionalApply already provides the full-pattern NULL emission.
func (t *translator) translateOptionalMatch(m *ast.OptionalMatch, child LogicalPlan) (LogicalPlan, error) {
	if child == nil {
		// Pattern has no relationships (just a bare node like
		// `OPTIONAL MATCH (n:DoesNotExist)`): NodeScan returns zero rows
		// when no node matches, which would violate the openCypher
		// guarantee that OPTIONAL MATCH always emits at least one row
		// (NULL-extended) per driving outer row. With child==nil we
		// synthesise a SingleRow seed via an Argument leaf and wrap the
		// inner pattern in an OptionalApply, so the empty-result case
		// produces a single NULL-extended row.
		// Node-only OPTIONAL MATCH (`OPTIONAL MATCH (n)`): NodeScan
		// returns zero rows when no node matches, but openCypher 9
		// §3.2.4 requires at least one NULL-extended row. Wrap the
		// standalone pattern in an OptionalApply over an empty
		// Argument seed so the inner subtree's empty result becomes a
		// single NULL row.
		// Both node-only and relationship-bearing OPTIONAL MATCH at the
		// start of a query need an OptionalApply wrapper so an empty
		// pattern result still emits one NULL-extended row, per
		// openCypher 9 §3.2.4. The inner pattern itself uses regular
		// Expand (optional=false) because the OptionalApply now provides
		// the full-pattern NULL emission semantics; previously the
		// relationship-bearing branch returned the inner plan
		// unwrapped, so `OPTIONAL MATCH ()-[r]->()` on an empty graph
		// returned zero rows instead of one null row.
		inner, where, err := t.matchPattern(m.Pattern, wherePredicate(m.Where), nil, false)
		if err != nil {
			return nil, err
		}
		if where != nil {
			inner, err = t.translateExistsPredicate(where, inner)
			if err != nil {
				return nil, err
			}
		}
		optTag := nextArgTag()
		seed := NewArgumentWithTag(nil, optTag)
		return NewOptionalApplyWithTag(seed, inner, optTag), nil
	}

	// Build the inner pattern as a standalone subtree using a fresh Argument
	// tag that the surrounding OptionalApply node will then carry. The leading
	// Argument leaf in the inner subtree is wired so the OptionalApply's
	// exec.Argument seeds the outer row into it at execution time.
	child = t.checkEntities(child, m.Pattern.Paths...)
	optTag := nextArgTag()
	innerPlan, where, err := t.optionalInnerPattern(m.Pattern, wherePredicate(m.Where), child, optTag)
	if err != nil {
		return nil, err
	}
	if where != nil {
		innerPlan, err = t.translateExistsPredicate(where, innerPlan)
		if err != nil {
			return nil, err
		}
	}
	return NewOptionalApplyWithTag(child, innerPlan, optTag), nil
}

// wherePredicate returns the predicate of w, or nil.
func wherePredicate(w *ast.Where) ast.Expression {
	if w == nil {
		return nil
	}
	return w.Predicate
}

// optionalInnerPattern builds the inner subplan of an OPTIONAL MATCH when an
// outer driving subplan (child) is present. The leading node of the FIRST
// path whose variable is bound by child is replaced by an Argument leaf
// carrying outerArgTag — this leaf is the seam through which the surrounding
// OptionalApply injects the current outer row. Subsequent paths within the
// OPTIONAL MATCH use CorrelatedApply with freshly issued tags for further
// shared-variable joins, or plain Apply for Cartesian products.
//
// Relationships are built with Expand (NOT OptionalExpand) because the outer
// OptionalApply already provides the full-pattern NULL emission semantics.
//
// The returned plan is the inner subtree only; child is NOT included. The
// caller must wrap it with NewOptionalApplyWithTag(child, plan, outerArgTag).
// rest is the part of where the plan does not hold yet, as in [translator.matchPattern].
func (t *translator) optionalInnerPattern(pat *ast.Pattern, where ast.Expression, child LogicalPlan, outerArgTag uint32) (_ LogicalPlan, rest ast.Expression, _ error) {
	if pat == nil || len(pat.Paths) == 0 {
		// No paths — the inner subtree is just the Argument leaf so the outer
		// OptionalApply has something to drive (one inner row per outer row).
		return t.argument(t.facts(child), true, outerArgTag), where, nil
	}

	outer := t.facts(child)
	ctx := &optionalInnerCtx{outer: outer, outerVars: outer.live}
	pat, reversed := anchorPaths(pat, where, ctx.outerVars.has, t.freshAnonVar)
	defer t.enterReversed(reversed)()
	pat, late := splitLateProps(shortestLast(pat), ctx.outerVars.has, t.freshAnonVar)
	rest, late = t.takeSearchConds(pat, where, late)
	defer t.enterClause(pat, child)()
	// Any name visible to the outer scope is visible to the first inner path.
	ctx.innerBound = ctx.outerVars.layer()

	var plan LogicalPlan
	for _, pp := range pat.Paths {
		err := t.stopped()
		if err != nil {
			return nil, nil, err
		}
		plan, err = t.appendOptionalInnerPath(plan, pp, outerArgTag, ctx)
		if err != nil {
			return nil, nil, err
		}
	}

	// Edge case: the inner subtree did NOT consume outerArgTag (e.g. the OPTIONAL
	// MATCH's leading path has no shared variable AND we never wrapped with the
	// Argument leaf). Wrap the whole plan in a CorrelatedApply over an
	// outerArgTag Argument so the OptionalApply has a seam to drive.
	if !ctx.outerArgConsumed {
		outerLeaf := t.argument(ctx.outer, true, outerArgTag)
		plan = NewCorrelatedApplyWithTag(outerLeaf, plan, nextArgTag())
	}

	return t.applyLateProps(late, plan), rest, nil
}

// optionalInnerCtx threads the mutable bookkeeping that
// optionalInnerPattern accumulates while walking pat.Paths. It is local
// to the translator and never escapes.
type optionalInnerCtx struct {
	outer            *planFacts
	outerVars        nameView
	innerBound       nameView
	outerArgConsumed bool
}

// appendOptionalInnerPath translates one pp from the OPTIONAL MATCH and
// fuses it into the running plan. The dispatch over first-vs-subsequent
// and shared-with-outer-vs-inner now lives in dedicated helpers.
func (t *translator) appendOptionalInnerPath(
	plan LogicalPlan,
	pp *ast.PathPattern,
	outerArgTag uint32,
	ctx *optionalInnerCtx,
) (LogicalPlan, error) {
	named := pp
	if boundNodePath(pp, ctx.outerVars) {
		unnamed := *pp
		unnamed.Variable = nil
		pp = &unnamed
	}
	if plan == nil {
		leadVar, sharedWithOuter := correlationVar(pp, ctx.outerVars)
		out, err := t.firstOptionalPath(pp, outerArgTag, leadVar, sharedWithOuter, ctx)
		if err != nil {
			return nil, err
		}
		plan = out
	} else {
		leadVar, sharedWithInner := correlationVar(pp, ctx.innerBound)
		out, err := t.subsequentOptionalPath(plan, pp, leadVar, sharedWithInner, ctx)
		if err != nil {
			return nil, err
		}
		plan = out
	}

	if named != pp {
		plan = t.bindNodePath(named, plan)
	}
	for _, v := range pathPatternVars(named) {
		ctx.innerBound = ctx.innerBound.with(v)
	}
	t.recordClauseRels(pp)
	return plan, nil
}

// boundNodePath reports whether pp is a named path of one node that bound holds:
// `q = (a)`.
func boundNodePath(pp *ast.PathPattern, bound nameView) bool {
	return pp.Variable != nil && pp.Shortest == ast.ShortestNone && pp.Head != nil && pp.Head.Next == nil &&
		pp.Head.Node != nil && pp.Head.Node.Variable != nil && bound.has(*pp.Head.Node.Variable)
}

// bindNodePath binds the path pp ([boundNodePath]) over plan, inside an OPTIONAL MATCH.
//
// A path is read from the columns of its elements. The only column here is that of the
// node, which the outer row holds whether or not the pattern matches, so the path would
// not be null when it does not: "either the whole pattern is matched, or nothing is
// matched" (openCypher 9, OPTIONAL MATCH; rmp #3877). It is read from a copy of the node
// that the optional side adds.
func (t *translator) bindNodePath(pp *ast.PathPattern, plan LogicalPlan) LogicalPlan {
	list := &ast.ListLiteral{Elements: []ast.Expression{&ast.Variable{Name: *pp.Head.Node.Variable}}}
	node := t.freshAnonVar()
	return NewNamedPath(*pp.Variable, []PathChainElement{{NodeVar: node, IsLeading: true}},
		NewUnwindExpr(list.String(), list, node, plan))
}

// firstOptionalPath handles the first path of the OPTIONAL MATCH.
// When the leading variable is bound by the outer scope, the
// Argument leaf carries outerArgTag directly; otherwise a
// CorrelatedApply over an outerArgTag Argument leaf wraps the path so
// the surrounding OptionalApply still has a seam to drive.
func (t *translator) firstOptionalPath(
	pp *ast.PathPattern,
	outerArgTag uint32,
	leadVar string,
	sharedWithOuter bool,
	ctx *optionalInnerCtx,
) (LogicalPlan, error) {
	if !sharedWithOuter && readsRow(pp, ctx.innerBound) {
		sharedWithOuter, leadVar = true, ""
	}
	if sharedWithOuter && !ctx.outerArgConsumed {
		ctx.outerArgConsumed = true
		// The leaf holds the whole outer scope: the WHERE may read any of it, and an
		// EXISTS there sees what the plan below it holds (rmp #3886).
		return t.matchPathPatternWithArg(pp, false, leadVar, t.argument(ctx.outer, true, outerArgTag), ctx.innerBound)
	}
	p, err := t.matchPathPattern(pp, false, "", ctx.innerBound)
	if err != nil {
		return nil, err
	}
	// The first path has no shared variable with the outer. Join it to an
	// Argument leaf carrying the outer vars.
	ctx.outerArgConsumed = true
	argLeaf := t.argument(ctx.outer, true, outerArgTag)
	return t.joinPath(argLeaf, p, pp, ctx.outerVars), nil
}

// peelOuterDestRebinding strips from p every Selection whose predicate reads
// an outer-bound variable: the destRebinding equality comparing an inner-only
// synthetic variable with an outer one, and an inline property map whose value
// is an expression over an outer variable — `x.k = p[0]` for `(x {k: p[0]})`,
// or the `all(… WHERE el.k = p[0])` form of a variable-length relationship's map
// (rmp #2907). p is the inner arm of a plain Apply, built against a fresh
// schema, so no such predicate can hold where it stands. The returned body is p
// with those Selections removed; hoisted carries the removed nodes in
// top-to-bottom order so the caller can re-apply them on the outer plan, where
// the combined outer||inner row carries every column they read. Moving a
// Selection above the operators of a single path pattern is result-identical:
// each of them only adds columns to the rows it keeps.
func peelOuterDestRebinding(p LogicalPlan, outerVars nameView) (LogicalPlan, []*Selection) {
	var hoisted []*Selection
	// Phase 1: peel from the very top of p (top-of-Selection-chain stripping).
	for {
		sel, ok := p.(*Selection)
		if !ok || !selectionReadsOuterVar(sel, outerVars) {
			break
		}
		hoisted = append(hoisted, sel)
		p = sel.Child
	}
	// Phase 2: deep peel — when the inner subtree contains such a Selection
	// (a rel-rebinding or dest-rebinding equality, or an inline property map
	// on a later element of the path) BURIED below other operators
	// (e.g. inside a chained VLE+Expand pattern: the outer `r` is bound,
	// the inner Expand emits `__anon_rel_r`, the Selection `r =
	// __anon_rel_r` sits between the Expand and a subsequent VLE step),
	// peel those too. Since the plain-Apply inner side has no access to
	// outer columns at runtime, the Selection cannot evaluate `r` in
	// place and would always reject. Hoisting it above the Apply, where
	// the combined outer||inner row makes both `r` and `__anon_rel_r`
	// reachable, restores the join. Closes Match4 [7]'s bound-rel-mid-
	// pattern shape.
	p = deepPeelOuterRebindings(p, outerVars, &hoisted)
	return p, hoisted
}

// deepPeelOuterRebindings recursively walks p and replaces every
// Selection whose predicate references an outer-bound variable (see
// [selectionReadsOuterVar]) with its child, appending the Selection to *hoisted in document
// order (top-most first). The walker stops at operators that introduce
// a fresh schema scope (Projection / EagerAggregation) because peeling
// across such a boundary would lift a Selection above the projection
// that produced its inner-side variable.
func deepPeelOuterRebindings(p LogicalPlan, outerVars nameView, hoisted *[]*Selection) LogicalPlan { // case-per-operator dispatch
	if p == nil {
		return nil
	}
	if _, isProj := p.(*Projection); isProj {
		return p
	}
	if _, isAgg := p.(*EagerAggregation); isAgg {
		return p
	}
	if sel, ok := p.(*Selection); ok && selectionReadsOuterVar(sel, outerVars) {
		*hoisted = append(*hoisted, sel)
		return deepPeelOuterRebindings(sel.Child, outerVars, hoisted)
	}
	children := p.Children()
	if len(children) == 0 {
		return p
	}
	// Single-child operators (Selection, Sort, Top, Limit, Distinct,
	// NamedPath, Eager, Expand, OptionalExpand, VarLengthExpand,
	// ProduceResults): rebuild with the recursively-peeled child via the
	// operator's exposed setter. We use reflection-free local switches
	// for the operators we know about; unknown multi-child operators
	// stop the descent so we do not accidentally peel across an Apply
	// boundary.
	switch n := p.(type) {
	case *Selection:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Sort:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Top:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Limit:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Distinct:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Skip:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *NamedPath:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *EntityCheck:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Eager:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *Expand:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *OptionalExpand:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	case *VarLengthExpand:
		newChild := deepPeelOuterRebindings(n.Child, outerVars, hoisted)
		if newChild == n.Child {
			return n
		}
		cp := *n
		cp.Child = newChild
		return &cp
	}
	// Default: leave the operator and its children untouched. Multi-child
	// operators (Apply, CorrelatedApply, OptionalApply) define their own
	// inner-side scope; peeling across them is not safe.
	return p
}

// selectionReadsOuterVar reports whether sel carries a parsed predicate that
// may read a variable in outerVars. A Selection with no parsed predicate is a
// pass-through and is never hoisted.
func selectionReadsOuterVar(sel *Selection, outerVars nameView) bool {
	return sel.PredicateExpr != nil && referencesOuterVar(sel.PredicateExpr, outerVars.has)
}

// referencesOuterVar reports whether e may read a variable isOuter accepts. It
// decides whether an equality Selection built inside the inner arm of a plain
// Apply must be hoisted above the Apply: that arm is built against a fresh
// schema, so an outer variable read in place evaluates to null and the equality
// rejects every row. An inline property map whose value is any expression over
// an outer variable is such a Selection — `(x {k: p})`, `(x {k: p.q})`,
// `(x {k: p[0]})`, `(x {k: toLower(p)})`, `(x {k: p + 1})` (rmp #2907).
//
// The walk descends every sub-expression. The two answers are not symmetric in
// cost: a false "no" leaves a predicate that can never hold where it cannot see
// its operand, while a false "yes" only moves a correct predicate above the
// Apply, where the combined outer||inner row carries every column it reads and
// the result is identical. So an expression shape the walk does not model — a
// pattern or subquery expression, or an expression type added to the AST later
// — answers "yes", and a variable a comprehension or reduce binds locally is not
// told apart from an outer variable of the same name.
func referencesOuterVar(e ast.Expression, isOuter func(name string) bool) bool {
	for n := range ast.Walk(e) {
		if v, ok := n.(*ast.Variable); ok && isOuter(v.Name) || !ast.ReadsPartsOnly(n) {
			return true
		}
	}
	return false
}

// subsequentOptionalPath handles the n-th (n>0) path of the OPTIONAL
// MATCH. A path that shares its leading variable with the inner-bound
// set joins via CorrelatedApply with a fresh tag; an independent path
// joins via a plain Apply (Cartesian product).
func (t *translator) subsequentOptionalPath(
	plan LogicalPlan,
	pp *ast.PathPattern,
	leadVar string,
	sharedWithInner bool,
	ctx *optionalInnerCtx,
) (LogicalPlan, error) {
	if !sharedWithInner && readsRow(pp, ctx.innerBound) {
		sharedWithInner, leadVar = true, ""
	}
	if sharedWithInner {
		tag := nextArgTag()
		p, err := t.matchPathPatternWithArg(pp, false, leadVar, leadArgument(leadVar, tag), ctx.innerBound)
		if err != nil {
			return nil, err
		}
		return NewCorrelatedApplyWithTag(plan, p, tag), nil
	}
	p, err := t.matchPathPattern(pp, false, "", ctx.innerBound)
	if err != nil {
		return nil, err
	}
	return t.joinPath(plan, p, pp, ctx.innerBound), nil
}

// matchPattern translates a MATCH Pattern (comma-separated path list) into a
// plan. Comma-separated patterns are joined on shared variables using
// CorrelatedApply when a shared variable is present; otherwise they are
// composed via Apply (Cartesian product).
//
// When child is non-nil (preceding reading clauses already produced a plan),
// child is used as the outer side of the first join, and the first path is
// itself eligible for the shared-variable rewrite against child.Vars().
//
// where is the predicate of the clause, or nil. It says which nodes have a constant key
// ([anchorPaths]), and the shortest paths of the pattern are searched under the part that
// reads them ([translator.takeSearchConds]). The caller applies rest, the other part, nil
// when there is none.
func (t *translator) matchPattern(pat *ast.Pattern, where ast.Expression, child LogicalPlan, optional bool) (_ LogicalPlan, rest ast.Expression, _ error) {
	if pat == nil || len(pat.Paths) == 0 {
		return child, where, nil
	}

	child = t.checkEntities(child, pat.Paths...)
	var plan LogicalPlan
	var boundVars nameView
	if child != nil {
		plan = child
		// Use the variables in scope rather than every variable of the plan:
		// after a Projection (WITH a, r) the upstream-only variables (e.g.
		// `b`) are no longer in scope at this point, so the rebinding
		// equality (`b = __anon_0_to_b`) must NOT fire. Without this fix
		// the Selection evaluates Variable{b} against a row whose schema
		// has no `b`, yielding NULL, and the rebinding always rejects —
		// closing the entire second MATCH.
		boundVars = t.facts(child).live.layer()
	}
	var reversed []string
	if t.perRow && !optional {
		pat, reversed = anchorPaths(pat, where, boundVars.has, t.freshAnonVar)
	}
	defer t.enterReversed(reversed)()
	pat, late := splitLateProps(shortestLast(pat), boundVars.has, t.freshAnonVar)
	rest, late = t.takeSearchConds(pat, where, late)
	defer t.enterClause(pat, child)()
	pure := t.pureBoundRelPath(pat, child)
	if pure >= 0 {
		// The path is planned as nothing, so no hop of it checks the others:
		// record its relationship first and every other path checks it.
		t.recordClauseRels(pat.Paths[pure])
	}

	for i, pp := range pat.Paths {
		if err := t.stopped(); err != nil {
			return nil, nil, err
		}
		// Detect whether this path's leading node variable (or, for a
		// shortest-path binding, its trailing endpoint) is already bound by
		// the cumulative plan. When it is, build the path with an Argument leaf
		// re-emitting the outer row, and wrap with CorrelatedApply so the
		// shared variable acts as a join key.
		leadVar, shared := correlationVar(pp, boundVars)

		if plan == nil {
			// First path with no preceding child: build as a standalone subtree.
			p, err := t.matchPathPattern(pp, optional, "", boundVars)
			if err != nil {
				return nil, nil, err
			}
			plan = p
			for _, v := range pathPatternVars(pp) {
				boundVars = boundVars.with(v)
			}
			t.recordClauseRels(pp)
			continue
		}

		// Pure bound-rel pass-through: when every relationship and named
		// node in the path is already in scope (forwarded by an upstream
		// MATCH/WITH) and no inline filter narrows the match further, the
		// path needs no Scan/Expand — the upstream row already carries
		// every binding the pattern names.
		if i == pure {
			// A null relationship matches nothing (rmp #3834).
			plan = notNull(plan, pathRelVars(pp)[0])
			for _, v := range pathPatternVars(pp) {
				boundVars = boundVars.with(v)
			}
			continue
		}

		if !shared && readsRow(pp, boundVars) {
			shared, leadVar = true, ""
		}
		if shared {
			// Build the path's inner subtree with an Argument leaf carrying a
			// shared tag. The CorrelatedApply node uses the same tag so the
			// physical builder can route the same exec.Argument instance.
			tag := nextArgTag()
			innerPlan, err := t.matchPathPatternWithArg(pp, optional, leadVar, leadArgument(leadVar, tag), boundVars)
			if err != nil {
				return nil, nil, err
			}
			plan = NewCorrelatedApplyWithTag(plan, innerPlan, tag)
		} else {
			// No shared variable — fall back to plain Apply (Cartesian product).
			p, err := t.matchPathPattern(pp, optional, "", boundVars)
			if err != nil {
				return nil, nil, err
			}
			plan = t.joinPath(plan, p, pp, boundVars)
		}
		for _, v := range pathPatternVars(pp) {
			boundVars = boundVars.with(v)
		}
		t.recordClauseRels(pp)
	}
	return t.applyLateProps(late, plan), rest, nil
}

// enterClause opens the relationship-uniqueness scope of one MATCH or OPTIONAL
// MATCH clause over child and returns the function that closes it.
//
// Uniqueness binds the relationships of one pattern together. A relationship
// variable bound by an earlier clause takes part only when the pattern names it
// again; one the pattern does not name may bind the same relationship as any hop
// here (openCypher 9, MATCH; rmp #2921).
//
// It also notes whether a variable of child can hold a deleted entity ([planFacts.gone]).
func (t *translator) enterClause(pat *ast.Pattern, child LogicalPlan) (leave func()) {
	prevOuter, prevClause, prevGone := t.outerBoundRels, t.clauseRels, t.gone
	t.outerBoundRels, t.clauseRels, t.gone = reusedOuterRels(t.facts(child).rels, pat), nameView{}, t.facts(child).gone
	return func() { t.outerBoundRels, t.clauseRels, t.gone = prevOuter, prevClause, prevGone }
}

// joinPath joins body, the plan of the path pp, to plan with a plain [Apply]:
// pp shares no leading node with the variables in bound. The arms do not see each
// other's columns, so what relates them is applied above:
//
//   - the predicates of body that read a variable of bound (an equality on a
//     shared trailing node, a property map over an earlier variable) are hoisted
//     onto the combined row, where that variable resolves;
//   - the relationships of pp must differ from those of the clause's earlier
//     paths ([Apply.Disjoint], rmp #3778).
func (t *translator) joinPath(plan, body LogicalPlan, pp *ast.PathPattern, bound nameView) LogicalPlan {
	body, hoisted := peelOuterDestRebinding(body, bound)
	apply := NewApply(plan, body)
	if rels := pathRelVars(pp); len(rels) > 0 && !t.clauseRels.empty() {
		apply.Disjoint = &RelDisjoint{Outer: t.clauseRels.slice(), Inner: rels}
	}
	var out LogicalPlan = apply
	for _, sel := range hoisted {
		out = NewSelectionExpr(sel.Predicate, sel.PredicateExpr, out)
	}
	return out
}

// reusedOuterRels returns the members of outer — the relationship variables
// bound before the MATCH clause whose pattern is pat — that pat names as a
// relationship variable again. Those, and only those, take part in the
// relationship uniqueness of pat (rmp #2921).
func reusedOuterRels(outer nameView, pat *ast.Pattern) map[string]struct{} {
	out := map[string]struct{}{}
	if outer.empty() || pat == nil {
		return out
	}
	for _, pp := range pat.Paths {
		if pp == nil {
			continue
		}
		for el := pp.Head; el != nil; el = el.Next {
			if rp := el.Relationship; rp != nil && rp.Variable != nil {
				if outer.has(*rp.Variable) {
					out[*rp.Variable] = struct{}{}
				}
			}
		}
	}
	return out
}

// recordClauseRels adds the relationship variables of pp to the relationships the
// clause's later paths must differ from.
func (t *translator) recordClauseRels(pp *ast.PathPattern) {
	for _, v := range pathRelVars(pp) {
		t.clauseRels = t.clauseRels.with(v)
	}
}

// pathRelVars returns the relationship variables of pp, in pattern order. A
// shortestPath()/allShortestPaths() binding has none: the search it runs is not
// a relationship pattern of the clause.
func pathRelVars(pp *ast.PathPattern) []string {
	if pp == nil || pp.Shortest != ast.ShortestNone {
		return nil
	}
	var out []string
	for el := pp.Head; el != nil; el = el.Next {
		if rp := el.Relationship; rp != nil && rp.Variable != nil && *rp.Variable != "" {
			out = append(out, *rp.Variable)
		}
	}
	return out
}

// setPathVarOnVLE walks the plan tree depth-first and sets PathVar on
// EVERY VarLengthExpand node it finds, so that the physical builder can
// reconstruct the path from a chain of VLE emissions. When more than one
// VLE shares the same path variable (chained VLE pattern like `MATCH p
// = (a)-[*]->(b)-[*]->(c)`), each VLE registers a segment in
// bopts.pathVarMeta[pathVar].segments, and the projection iterates them
// in order to stitch the full path. The single-VLE case behaves
// identically to the previous "first-VLE-only" tagging because the
// segments slice ends up with one entry.
//
// The path is a variable of the scope from the first VLE up ([translator.derive]):
// the facts of the plans above one are derived again. tagged reports such a plan.
func (t *translator) setPathVarOnVLE(plan LogicalPlan, pathVar string) (tagged bool) {
	if plan == nil {
		return false
	}
	if vle, ok := plan.(*VarLengthExpand); ok {
		if vle.PathVar == "" {
			vle.PathVar = pathVar
		}
		tagged = true
		// Continue walking so chained VLEs also get tagged.
	}
	if ex, ok := plan.(*Expand); ok {
		if ex.PathVar == "" {
			ex.PathVar = pathVar
		}
		// Continue walking so a leading chain of Expands all tag
		// themselves; the physical builder folds each triplet into
		// pathVarMeta as a leading segment (Match6 [14]).
	}
	for _, child := range plan.Children() {
		tagged = t.setPathVarOnVLE(child, pathVar) || tagged
	}
	if tagged {
		delete(t.known, plan)
	}
	return tagged
}

// pathHasVarLength reports whether pp contains at least one variable-length
// relationship pattern (e.g. -[r*1..3]->). When true, the legacy VLE
// path-var pipeline is used for the named path; otherwise the new
// [NamedPath] operator is wrapped above the plan so the physical builder
// can reconstruct a PathValue from the alternating Expand triplets.
func pathHasVarLength(pp *ast.PathPattern) bool {
	if pp == nil {
		return false
	}
	for el := pp.Head; el != nil; el = el.Next {
		if el.Relationship != nil && el.Relationship.Range != nil {
			return true
		}
	}
	return false
}

// buildPathChain extracts the alternating node/rel description of pp into a
// canonical PathChainElement slice suitable for [NamedPath]. The first entry
// is the leading node (IsLeading=true); each subsequent entry describes a
// (relationship, destination-node) step in document order.
func buildPathChain(pp *ast.PathPattern) []PathChainElement {
	if pp == nil || pp.Head == nil {
		return nil
	}
	chain := make([]PathChainElement, 0, 4)
	head := pp.Head
	leadVar := ""
	if head.Node != nil && head.Node.Variable != nil {
		leadVar = *head.Node.Variable
	}
	chain = append(chain, PathChainElement{NodeVar: leadVar, IsLeading: true})
	for el := head.Next; el != nil; el = el.Next {
		if el.Relationship == nil || el.Node == nil {
			continue
		}
		nodeVar := ""
		if el.Node.Variable != nil {
			nodeVar = *el.Node.Variable
		}
		relVar := ""
		if el.Relationship.Variable != nil {
			relVar = *el.Relationship.Variable
		}
		relTypes := make([]string, len(el.Relationship.Types))
		copy(relTypes, el.Relationship.Types)
		chain = append(chain, PathChainElement{
			NodeVar:   nodeVar,
			RelVar:    relVar,
			RelTypes:  relTypes,
			Direction: relDirection(el.Relationship.Direction),
		})
	}
	return chain
}

// applyPathVar tags the resulting plan with the named-path variable. When pp
// contains a variable-length expansion the legacy VLE-tagging is used (the
// physical builder reconstructs a PathValue from the flat alternating list
// emitted by VarLengthExpand). Otherwise plan is wrapped with a [NamedPath]
// operator carrying the explicit alternating chain so the physical builder
// can reconstruct a PathValue from the (srcID, edgeID, dstID) triplets
// emitted by each fixed-length Expand step.
func (t *translator) applyPathVar(pp *ast.PathPattern, plan LogicalPlan) LogicalPlan {
	if pp == nil || pp.Variable == nil || plan == nil {
		return plan
	}
	if pathHasVarLength(pp) {
		t.setPathVarOnVLE(plan, *pp.Variable)
		return plan
	}
	np := NewNamedPath(*pp.Variable, buildPathChain(pp), plan)
	np.Reversed = slices.Contains(t.reversedPaths, *pp.Variable)
	return np
}

// leadingNodeVar returns the variable name of the path's leading node, or ""
// when the leading node is anonymous.
func leadingNodeVar(pp *ast.PathPattern) string {
	if pp == nil || pp.Head == nil || pp.Head.Node == nil || pp.Head.Node.Variable == nil {
		return ""
	}
	return *pp.Head.Node.Variable
}

// correlationVar returns the variable through which pp joins the variables in
// bound, and whether there is one. It is the leading node's variable when that
// is bound. A shortestPath()/allShortestPaths() binding has a second candidate:
// its search needs both endpoints on the same row, so when only the trailing
// endpoint is bound (`MATCH (a) MATCH p = shortestPath((b)-[*]-(a))`) that
// endpoint carries the correlation instead (rmp #3322). Any other path pattern
// correlates through its leading node only.
func correlationVar(pp *ast.PathPattern, bound nameView) (string, bool) {
	lead := leadingNodeVar(pp)
	if bound.has(lead) {
		return lead, true
	}
	if pp == nil || pp.Shortest == ast.ShortestNone || pp.Head == nil || pp.Head.Next == nil {
		return lead, false
	}
	if to := pp.Head.Next.Node; to != nil && to.Variable != nil {
		if bound.has(*to.Variable) {
			return *to.Variable, true
		}
	}
	return lead, false
}

// readsRow reports whether the search of pp reads the row the clause's earlier
// variables are on, although pp starts at no bound node: a shortestPath()
// ([translator.matchShortestPath]), or a variable-length hop over a list bound already
// ([VarLengthExpand.ListVar]).
func readsRow(pp *ast.PathPattern, bound nameView) bool {
	if pp == nil {
		return false
	}
	if pp.Shortest != ast.ShortestNone {
		return true
	}
	for el := pp.Head; el != nil; el = el.Next {
		if boundRelList(el.Relationship, bound) {
			return true
		}
	}
	return false
}

// boundRelList reports whether rp is a variable-length hop whose variable is in bound.
func boundRelList(rp *ast.RelationshipPattern, bound nameView) bool {
	return rp != nil && rp.Range != nil && rp.Variable != nil && bound.has(*rp.Variable)
}

// pureBoundRelPath returns the index in pat of the one path that needs no plan
// because child already binds it ([isPureBoundRelPath]), or -1. At most one path
// is skipped: two of them must bind different relationships, and only a planned
// hop checks that (rmp #3778).
func (t *translator) pureBoundRelPath(pat *ast.Pattern, child LogicalPlan) int {
	if child == nil {
		return -1
	}
	vars := t.facts(child).vars
	for i, pp := range pat.Paths {
		if isPureBoundRelPath(pp, vars) {
			if t.gone {
				return -1 // the statement may have deleted it, and only a hop finds that
			}
			return i
		}
	}
	return -1
}

// deletes reports whether the statement holds a clause that deletes.
func (t *translator) deletes() bool {
	if t.root == nil {
		return false
	}
	if t.deleting == nil {
		found := false
		for n := range ast.Walk(t.root) {
			switch n.(type) {
			case *ast.Delete, *ast.DetachDelete:
				found = true
			}
			if found {
				break
			}
		}
		t.deleting = &found
	}
	return *t.deleting
}

// isPureBoundRelPath reports whether pp is a single relationship already in
// outputVars (so it was forwarded by an upstream WITH/MATCH) between two nodes
// that are anonymous-with-no-filter. Such a path adds no new
// constraints: the upstream row already binds the rel, and the anonymous
// endpoints are trivially satisfied by the rel's actual start/end. A longer path
// does add some: its relationships are adjacent and pairwise distinct. An
// undirected one matches the relationship once in each direction, so it is planned
// (rmp #3842).
//
// Bound endpoints are deliberately rejected — `MATCH (a)-[r]->(b)` with
// every variable in scope LOOKS like a no-op but in practice an
// upstream aggregating WITH does not always preserve the
// RelationshipValue at the column the projection later reads from, so
// the second MATCH's Expand is the channel that re-resolves r's
// metadata against the live graph. Skipping in that case surfaces the
// upstream's NULL.
//
// outputVars is restricted to the names exposed by the child plan's
// Vars() (post-Projection) rather than the cumulative boundVars set,
// because boundVars also contains stale pre-projection names. Without
// this restriction `WITH r AS r2 MATCH ()-[r2]->()` could skip the
// second MATCH when r2 is shadowed by an earlier scope.
//
// The pattern is rejected when:
//   - the path carries a path-binding variable (`p = (...)`),
//   - any relationship is unnamed, undirected, in a variable-length quantifier,
//     or carries an inline type/property predicate,
//   - any node has inline labels, properties, or a non-anonymous
//     variable.
func isPureBoundRelPath(pp *ast.PathPattern, outputVars nameView) bool {
	if pp == nil || pp.Head == nil {
		return false
	}
	if pp.Variable != nil || pp.Shortest != ast.ShortestNone {
		return false
	}
	if pp.Head.Next == nil || pp.Head.Next.Next != nil {
		return false
	}
	sawBoundRel := false
	for el := pp.Head; el != nil; el = el.Next {
		if el.Node != nil {
			if len(el.Node.Labels) > 0 || el.Node.Properties != nil {
				return false
			}
			if el.Node.Variable != nil {
				return false
			}
		}
		if el.Relationship != nil {
			if el.Relationship.Direction == ast.RelDirectionNone {
				return false
			}
			if el.Relationship.Variable == nil {
				return false
			}
			if !outputVars.has(*el.Relationship.Variable) {
				return false
			}
			if el.Relationship.Range != nil {
				return false
			}
			if len(el.Relationship.Types) > 0 || el.Relationship.Properties != nil {
				return false
			}
			sawBoundRel = true
		}
	}
	return sawBoundRel
}

// lastSyntheticToFor walks plan top-down looking for an Expand-family
// node whose ToVar matches the `__anon_N_to_<toVar>` synthetic naming
// convention emitted by matchExpandStepBoundWithFrom's destRebinding
// branch. Returns the synthetic name when found, otherwise falls back
// to toVar. The lookup follows single-child wrappers (Selection)
// because the destRebinding equality Selection sits directly above
// the Expand that emitted the synthetic. Used by matchPathPattern /
// matchPathPatternWithArg to thread the synthetic as the next hop's
// fromVar when destRebinding fires.
func lastSyntheticToFor(plan LogicalPlan, toVar string) string {
	suffix := "_to_" + toVar
	for cur := plan; cur != nil; {
		switch n := cur.(type) {
		case *Expand:
			if strings.HasSuffix(n.ToVar, suffix) {
				return n.ToVar
			}
			cur = n.Child
		case *OptionalExpand:
			if strings.HasSuffix(n.ToVar, suffix) {
				return n.ToVar
			}
			cur = n.Child
		case *VarLengthExpand:
			if strings.HasSuffix(n.ToVar, suffix) {
				return n.ToVar
			}
			cur = n.Child
		case *Selection:
			cur = n.Child
		default:
			return toVar
		}
	}
	return toVar
}

// hopRels holds the relationship variables the next hop of a path must differ from.
type hopRels struct {
	// siblings are those of the path's hops and, when the path reads the outer row's
	// columns, those of the clause's earlier paths: [Expand.SiblingRelVars].
	siblings nameView
	// excluded are those in scope of the path, those of the clause and those of
	// earlier clauses the pattern names again: [VarLengthExpand.ExcludedRelVars].
	excluded nameView
	// scope is the part of excluded taken from the plan so far.
	scope nameView
}

// hopRels returns the state before the first hop of a path that starts at plan.
func (t *translator) hopRels(plan LogicalPlan, siblings nameView) hopRels {
	h := hopRels{siblings: siblings, excluded: t.clauseRels, scope: t.facts(plan).rels}
	for _, v := range h.scope.slice() {
		h.excluded = h.excluded.with(v)
	}
	for _, v := range slices.Sorted(maps.Keys(t.outerBoundRels)) {
		h.excluded = h.excluded.with(v)
	}
	return h
}

// addHop adds to h the relationship variables a hop just translated into plan
// binds, for the cyphermorphism guard of the hops after it.
// That is the hop's own variable and, when that variable was already bound
// (`WITH r MATCH (a)-[r]->(b)<-[:R]-(a)`, or `WITH [r1, r2] AS rs MATCH
// (a)-[rs*]->(b)<-[:R]-(c)`), also the synthetic `__anon_N_rel_<var>` column the
// expansion wrote instead. The outer binding is compared with that column only
// by a Selection that may be hoisted above the scope of the later hops, where
// the outer name resolves to no column, so without the synthetic name a later
// hop could re-use the relationship the bound hop matched — for a fixed hop
// (rmp #2909) as for a variable-length one (rmp #2904).
func (t *translator) addHop(h hopRels, plan LogicalPlan, rp *ast.RelationshipPattern) hopRels {
	scope := t.facts(plan).rels
	for _, v := range scope.since(h.scope) {
		h.excluded = h.excluded.with(v)
	}
	h.scope = scope
	h.siblings = h.siblings.with(*rp.Variable)
	suffix := "_rel_" + *rp.Variable
	for cur := plan; cur != nil; {
		relVar := ""
		switch n := cur.(type) {
		case *Selection:
			cur = n.Child
			continue
		case *VarLengthExpand:
			relVar = n.RelVar
		case *Expand:
			relVar = n.RelVar
		case *OptionalExpand:
			relVar = n.RelVar
		}
		if relVar != *rp.Variable && strings.HasSuffix(relVar, suffix) {
			h.siblings = h.siblings.with(relVar)
		}
		return h
	}
	return h
}

// pathPatternVars collects all named node and relationship variables appearing
// in pp, including the optional path-binding variable. Anonymous nodes and
// relationships are skipped.
func pathPatternVars(pp *ast.PathPattern) []string {
	if pp == nil {
		return nil
	}
	var out []string
	if pp.Variable != nil {
		out = append(out, *pp.Variable)
	}
	el := pp.Head
	for el != nil {
		if el.Node != nil && el.Node.Variable != nil {
			out = append(out, *el.Node.Variable)
		}
		if el.Relationship != nil && el.Relationship.Variable != nil {
			out = append(out, *el.Relationship.Variable)
		}
		el = el.Next
	}
	return out
}

// matchPathPattern translates a single PathPattern into a scan/expand subtree.
// When sharedLeadVar is empty, the leading node is built as a fresh scan; when
// non-empty, the leading node must be handled by the caller (see
// matchPathPatternWithArg).
//
// boundVars is the set of variables already in scope (from outer correlation
// or earlier paths within the same MATCH). When an Expand step targets a
// destination variable in boundVars, the step is wrapped in a Selection that
// equates the freshly bound value with the previously bound one — turning the
// destination into an implicit join key rather than a redefinition.
func (t *translator) matchPathPattern(pp *ast.PathPattern, optional bool, sharedLeadVar string, boundVars nameView) (LogicalPlan, error) {
	if pp == nil || pp.Head == nil {
		return nil, nil
	}
	// The path binds its own names over the scope it opens in.
	boundVars = boundVars.layer()

	// A named shortestPath()/allShortestPaths() binding is translated to a
	// dedicated ShortestPath node rather than the ordinary scan/expand chain
	// (rmp #1692). The leading endpoint is scanned here ("" sharedLeadVar).
	if pp.Shortest != ast.ShortestNone {
		return t.matchShortestPath(pp, optional, "", nil, boundVars)
	}

	el := pp.Head

	// The first element is always a node; translate it as a scan unless the
	// caller has indicated this leading variable is shared with outer scope.
	var plan LogicalPlan
	prevNodeVar := ""
	if el.Node != nil {
		if sharedLeadVar != "" && el.Node.Variable != nil && *el.Node.Variable == sharedLeadVar {
			// Caller is expected to use matchPathPatternWithArg for this case.
			return nil, fmt.Errorf("ir: matchPathPattern called with sharedLeadVar but the leading node is not a plain scan; use matchPathPatternWithArg")
		}
		plan = t.matchNodeScan(el.Node)
		if el.Node.Variable != nil {
			boundVars = boundVars.with(*el.Node.Variable)
			prevNodeVar = *el.Node.Variable
		}
	}

	// Walk remaining (rel, node) pairs. prevNodeVar threads the previous node's
	// variable name into the next Expand step so its FromVar is correct.
	// Anonymous nodes are assigned a synthetic IR-only variable so a
	// subsequent hop can reference the destination column emitted by the
	// preceding Expand (without a name, fromVar="" forces the next step to
	// scan from an empty schema key and the chain breaks — see Match3 [17]).
	// Anonymous relationships likewise get a synthetic IR-only variable so
	// the relationship-isomorphism (cyphermorphism) guard can refer to their
	// edge column by name when later hops in the same pattern need to
	// exclude already-traversed edges.
	//
	// The relationships of the clause's preceding paths are not siblings here:
	// this subtree is one arm of a plain Apply and does not see their columns.
	// [translator.joinPath] checks them above the Apply.
	hops := t.hopRels(plan, nameView{})
	el = el.Next
	for el != nil {
		if err := t.stopped(); err != nil {
			return nil, err
		}
		if el.Relationship != nil && el.Node != nil {
			if el.Node.Variable == nil {
				synth := t.freshAnonVar()
				el.Node.Variable = &synth
			}
			if el.Relationship.Variable == nil {
				synth := t.freshAnonVar()
				el.Relationship.Variable = &synth
			}
			nodeAlreadyBound := boundVars.has(*el.Node.Variable)
			plan = t.matchExpandStepBoundWithFromSiblings(el.Relationship, el.Node, plan, optional, boundVars, prevNodeVar, hops)
			next := *el.Node.Variable
			if nodeAlreadyBound {
				// destRebinding fired: the Expand emitted a synthetic
				// `__anon_N_to_<toVar>` column. Subsequent hops must
				// thread that synthetic as fromVar — schema[<toVar>]
				// points at the outer column (or no column at all in
				// inner-subtree scope), so reading from the logical
				// name would scan row[0] (the leaf scan target).
				// Closes ExistentialSubquery3 [2]'s chained
				// `(l)<-[:R]-(n)-[:R]->(m)`.
				next = lastSyntheticToFor(plan, *el.Node.Variable)
			}
			prevNodeVar = next
			boundVars = boundVars.with(*el.Node.Variable).with(*el.Relationship.Variable)
			hops = t.addHop(hops, plan, el.Relationship)
		} else {
			return nil, errHopIncomplete("MATCH")
		}
		el = el.Next
	}
	plan = t.applyPathVar(pp, plan)
	return plan, nil
}

// matchPathPatternWithArg translates a single PathPattern whose leading node
// is already bound (its variable appears in an outer scope), or, when sharedLeadVar
// is empty, one whose leading node is not bound but which reads the outer row all the
// same ([readsRow]). It places leaf at the start of the subtree so the inner pipeline
// observes the outer row, then layers Expand operators on top using sharedLeadVar as
// the source. The leaf's
// Tag is that of the enclosing CorrelatedApply or OptionalApply, so the physical
// builder routes the matching exec.Argument instance from there.
//
// Inline label/property predicates on the leading node still need enforcing,
// since the outer row only guarantees a value of the right NodeID — not a
// matching label or property. They are emitted as Selection operators on top
// of the Argument leaf.
func (t *translator) matchPathPatternWithArg(pp *ast.PathPattern, optional bool, sharedLeadVar string, leaf *Argument, boundVars nameView) (LogicalPlan, error) {
	if pp == nil || pp.Head == nil {
		return nil, nil
	}
	// The path binds its own names over the scope it opens in.
	boundVars = boundVars.layer()

	// A named shortestPath()/allShortestPaths() binding whose leading endpoint
	// is shared with outer scope: translate to a ShortestPath node with an
	// Argument leaf carrying the shared tag (rmp #1692).
	if pp.Shortest != ast.ShortestNone {
		return t.matchShortestPath(pp, optional, sharedLeadVar, leaf, boundVars)
	}

	free := sharedLeadVar == "" && pp.Head.Node != nil
	if free {
		if pp.Head.Node.Variable == nil {
			// Named in a copy: the body of a subquery is shared between executions, and
			// its first nodes are left unnamed there ([NameSubqueryAnonymousEntities]).
			synth := t.freshAnonVar()
			named, head, node := *pp, *pp.Head, *pp.Head.Node
			node.Variable, head.Node, named.Head = &synth, &node, &head
			pp = &named
		}
		sharedLeadVar = *pp.Head.Node.Variable
	}
	el := pp.Head
	if el.Node == nil || el.Node.Variable == nil || *el.Node.Variable != sharedLeadVar {
		return nil, fmt.Errorf("ir: matchPathPatternWithArg called with mismatched shared variable")
	}

	var plan LogicalPlan = leaf
	// The list of the first hop names the nodes the path can start from, unless it may
	// be empty: then every node is one.
	fromList := free && el.Next != nil && boundRelList(el.Next.Relationship, boundVars) && minHops(el.Next.Relationship) > 0
	if free && !fromList {
		// The scan does not see the columns of the row it is joined to: what the node's
		// map reads of them is checked above the join (rmp #3911).
		scan, late := peelOuterDestRebinding(t.matchNodeScan(el.Node), boundVars)
		plan = NewApply(leaf, scan)
		for _, sel := range late {
			plan = NewSelectionExpr(sel.Predicate, sel.PredicateExpr, plan)
		}
	}
	boundVars = boundVars.with(sharedLeadVar)
	prevNodeVar := sharedLeadVar

	switch {
	case free:
	case t.gone && startReadsNode(el):
		plan = boundNode(plan, sharedLeadVar)
	case el.Next == nil && len(el.Node.Labels) == 0:
		// Nothing else of the path reads the node, and null matches no node
		// (Match3 [27]; rmp #3834).
		plan = notNull(plan, sharedLeadVar)
	}
	// Enforce any label/property constraints declared on the leading node.
	// Wrap label predicates in a typed AST node so the physical builder
	// evaluates them via expr.Eval — opaque string predicates fall through
	// to the always-true filter.
	if !free {
		plan = t.matchApplyNodeFilter(el.Node, sharedLeadVar, plan)
	}

	// Walk remaining (rel, node) pairs. prevNodeVar threads the previous node's
	// variable name into the next Expand step so its FromVar is correct.
	// Anonymous nodes are assigned a synthetic IR-only variable so a
	// subsequent hop can reference the destination column emitted by the
	// preceding Expand (without a name, fromVar="" forces the next step to
	// scan from an empty schema key and the chain breaks — see Match3 [17]).
	//
	// The relationships of the clause's preceding paths are siblings of every
	// hop: this subtree shares the outer row's columns (openCypher 9,
	// Uniqueness).
	hops := t.hopRels(plan, t.clauseRels)
	el = el.Next
	for el != nil {
		if err := t.stopped(); err != nil {
			return nil, err
		}
		if el.Relationship != nil && el.Node != nil {
			if el.Node.Variable == nil {
				synth := t.freshAnonVar()
				el.Node.Variable = &synth
			}
			if el.Relationship.Variable == nil {
				synth := t.freshAnonVar()
				el.Relationship.Variable = &synth
			}
			nodeAlreadyBound := boundVars.has(*el.Node.Variable)
			plan = t.matchExpandStepBoundWithFromSiblings(el.Relationship, el.Node, plan, optional, boundVars, prevNodeVar, hops)
			if fromList {
				t.bindFromList(plan)
				plan = t.matchApplyNodeFilter(pp.Head.Node, sharedLeadVar, plan)
				fromList = false
			}
			next := *el.Node.Variable
			if nodeAlreadyBound {
				// destRebinding fired: the Expand emitted a synthetic
				// `__anon_N_to_<toVar>` column. Subsequent hops must
				// thread that synthetic as fromVar — schema[<toVar>]
				// points at the outer column (or no column at all in
				// inner-subtree scope), so reading from the logical
				// name would scan row[0] (the leaf scan target).
				// Closes ExistentialSubquery3 [2]'s chained
				// `(l)<-[:R]-(n)-[:R]->(m)`.
				next = lastSyntheticToFor(plan, *el.Node.Variable)
			}
			prevNodeVar = next
			boundVars = boundVars.with(*el.Node.Variable).with(*el.Relationship.Variable)
			hops = t.addHop(hops, plan, el.Relationship)
		} else {
			return nil, errHopIncomplete("MATCH")
		}
		el = el.Next
	}
	plan = t.applyPathVar(pp, plan)
	return plan, nil
}

// bindFromList makes the hop over a bound list at the top of plan, under its
// predicates, bind its start node ([VarLengthExpand.BindsFrom]).
func (t *translator) bindFromList(plan LogicalPlan) {
	for {
		delete(t.known, plan)
		switch p := plan.(type) {
		case *VarLengthExpand:
			p.BindsFrom = true
			return
		case *Selection:
			plan = p.Child
		default:
			return
		}
	}
}

// minHops returns the lower bound of the variable-length hop rp: one, when it is not
// written (openCypher 9 §3.2.3.2).
func minHops(rp *ast.RelationshipPattern) int {
	if rp.Range.Min != nil {
		return int(*rp.Range.Min)
	}
	return 1
}

// leadArgument returns the leaf of a path that joins the plan before it on the variable
// lead ("" for none).
func leadArgument(lead string, tag uint32) *Argument {
	if lead == "" {
		return NewArgumentWithTag(nil, tag)
	}
	return NewArgumentWithTag([]string{lead}, tag)
}

// notNull returns plan without the rows on which the variable v is null.
func notNull(plan LogicalPlan, v string) *Selection {
	e := &ast.UnaryOp{Operator: "IS NOT NULL", Operand: &ast.Variable{Name: v}}
	return NewSelectionExpr(e.String(), e, plan)
}

// boundNode returns plan without the rows on which v, a variable bound before the clause,
// is null or a node that an earlier clause deleted ([Selection.BoundNode]). No pattern finds
// such a node (rmp #4139). [translator.enterClause] says whether there can be one.
//
// The test asks the graph as it is when the row passes, which gives the answer as of the
// start of the clause:
//
//   - every deletion of the earlier clauses is done by then: the clause reads, so
//     [translator.isolateReads] has put an [Eager] below it;
//   - no deletion of a later clause has begun: the test is a read that is not stable
//     ([translator.unstableReads]), so [translator.isolateWrites] puts an Eager between it
//     and any clause that deletes.
//
// A node that the clause itself finds needs no test, and gets none: it was there when the
// clause read it, and what a later clause deletes is not to be seen here.
func boundNode(plan LogicalPlan, v string) LogicalPlan {
	sel := notNull(plan, v)
	sel.BoundNode = v
	return sel
}

// startReadsNode reports whether the path from the bound node head needs [boundNode]: a label
// and a relationship see by themselves that the node is gone, but the pattern of the node
// alone and a path of length zero read nothing of it, and a property map raises an error.
func startReadsNode(head *ast.PathElement) bool {
	if head.Next == nil || head.Node.Properties != nil {
		return true
	}
	rp := head.Next.Relationship
	return rp != nil && rp.Range != nil && minHops(rp) == 0
}

// matchShortestPath translates a named shortestPath()/allShortestPaths()
// binding (pp.Shortest != ShortestNone) into a [ShortestPath] IR node. By the
// time sema has run the inner pattern is guaranteed to be exactly one
// relationship between two node patterns (a, b); this builder relies on that
// shape.
//
// The Child plan must produce both endpoint columns. The leading endpoint is
// bound either from outer scope (sharedLeadVar non-empty → leaf, the same
// mechanism matchPathPatternWithArg uses) or by a
// fresh scan. When sharedLeadVar names the trailing endpoint instead (only it is
// bound outside, rmp #3322) the roles swap: the trailing endpoint is the
// Argument leaf and the leading one is scanned and cross-joined. The trailing
// endpoint is reused when already in boundVars
// (`MATCH (a),(b) MATCH p=shortestPath((a)-[*]-(b))`, the canonical form) and
// otherwise scanned and cross-joined. Inline label/property predicates on
// either endpoint are enforced as Selections so the operator only searches
// between matching anchors.
func (t *translator) matchShortestPath(pp *ast.PathPattern, optional bool, sharedLeadVar string, leaf *Argument, boundVars nameView) (LogicalPlan, error) {
	from := pp.Head.Node
	if from == nil || pp.Head.Next == nil || pp.Head.Next.Relationship == nil || pp.Head.Next.Node == nil {
		return nil, fmt.Errorf("ir: shortestPath inner pattern is not a single relationship between two nodes")
	}
	rp := pp.Head.Next.Relationship
	to := pp.Head.Next.Node

	// Assign synthetic names to anonymous endpoints so the ShortestPath node has
	// concrete FromVar/ToVar columns to read.
	if from.Variable == nil {
		v := t.freshAnonVar()
		from.Variable = &v
	}
	if to.Variable == nil {
		v := t.freshAnonVar()
		to.Variable = &v
	}
	fromVar := *from.Variable
	toVar := *to.Variable

	// The endpoint shared with outer scope is built first. It is the leading
	// node unless only the trailing endpoint is bound outside (see
	// [correlationVar], rmp #3322); the search direction is unaffected, since
	// the ShortestPath node still reads FromVar and ToVar by name.
	first, firstVar, second, secondVar := from, fromVar, to, toVar
	// alive tests an endpoint that was bound before the path.
	before := boundVars
	alive := func(plan LogicalPlan, v string) LogicalPlan {
		if t.gone && before.has(v) {
			return boundNode(plan, v)
		}
		return plan
	}
	if sharedLeadVar != "" && sharedLeadVar == toVar && sharedLeadVar != fromVar {
		first, firstVar, second, secondVar = to, toVar, from, fromVar
	}

	// Build the first endpoint's subtree.
	var child LogicalPlan
	if sharedLeadVar != "" {
		// Endpoint shared with outer scope: re-emit the outer row.
		child = alive(leaf, firstVar)
		boundVars = boundVars.with(sharedLeadVar)
		if len(first.Labels) > 0 {
			child = t.matchApplyNodeLabels(first, firstVar, child)
		}
		if first.Properties != nil {
			child = buildPropertySelection(firstVar, first.Properties, child)
		}
	} else if boundVars.has(firstVar) {
		// Already bound by the cumulative plan but not the shared lead (e.g. a
		// second path in the same MATCH). An Argument leaf with no tag re-emits
		// it; the matchPattern driver wraps us in Apply/CorrelatedApply.
		child = alive(NewArgument([]string{firstVar}), firstVar)
	} else {
		child = t.matchNodeScan(first)
		boundVars = boundVars.with(firstVar)
		if leaf != nil {
			// No endpoint is bound outside, but a predicate of the path may read
			// the outer row, and it is evaluated during the search (rmp #3849).
			child = NewApply(leaf, child)
		}
	}

	// Bind the other endpoint. When already in scope it travels on the row;
	// otherwise scan it and cross-join (Apply) so both columns are present.
	if !boundVars.has(secondVar) {
		secondScan := t.matchNodeScan(second)
		child = NewApply(child, secondScan)
	} else {
		// Re-enforce inline label/property predicates on the bound endpoint.
		if secondVar != firstVar {
			child = alive(child, secondVar)
		}
		if len(second.Labels) > 0 {
			child = t.matchApplyNodeLabels(second, secondVar, child)
		}
		if second.Properties != nil {
			child = buildPropertySelection(secondVar, second.Properties, child)
		}
	}

	relVar := ""
	if rp.Variable != nil {
		relVar = *rp.Variable
	}
	relTypes := make([]string, len(rp.Types))
	copy(relTypes, rp.Types)
	dir := relDirection(rp.Direction)

	// Hop bounds. A fixed-length inner relationship (no Range) means *1..1; a
	// variable-length one uses its quantifier (sema has constrained the lower
	// bound to 0 or 1). Unbounded upper is encoded as math.MaxInt, matching
	// VarLengthExpand.
	minDepth, maxDepth := 1, 1
	if rp.Range != nil {
		minDepth, maxDepth = 1, math.MaxInt
		if rp.Range.Min != nil {
			minDepth = int(*rp.Range.Min)
		}
		if rp.Range.Max != nil {
			maxDepth = int(*rp.Range.Max)
		}
	}

	pathVar := ""
	if pp.Variable != nil {
		pathVar = *pp.Variable
	}

	var plan LogicalPlan = NewShortestPath(
		pp.Shortest == ast.ShortestAll, optional,
		fromVar, toVar, pathVar, relVar, relTypes, dir, minDepth, maxDepth, child,
	)
	if cond := t.searchConds[pp]; cond != nil {
		delete(t.searchConds, pp)
		sel := NewSelectionExpr(cond.String(), cond, plan)
		sel.InSearch = true
		plan = sel
	}
	return plan, nil
}

// matchApplyNodeLabels wraps plan with a LabelPredicate Selection enforcing the
// node pattern's labels on an already-emitted node column. Used by
// [matchShortestPath] to re-check a bound endpoint's labels.
func (t *translator) matchApplyNodeLabels(np *ast.NodePattern, nodeVar string, plan LogicalPlan) LogicalPlan {
	if len(np.Labels) == 0 {
		return plan
	}
	labels := make([]string, len(np.Labels))
	copy(labels, np.Labels)
	lp := &ast.LabelPredicate{
		Receiver: &ast.Variable{Name: nodeVar},
		Labels:   labels,
	}
	return NewSelectionExpr(lp.String(), lp, plan)
}

// matchNodeScan produces AllNodesScan or NodeByLabelScan for a NodePattern,
// with inline property predicates wrapped as Selection operators immediately
// above the scan — the lowest legal position.
func (t *translator) matchNodeScan(np *ast.NodePattern) LogicalPlan {
	nodeVar := ""
	if np.Variable != nil {
		nodeVar = *np.Variable
	}

	if len(np.Labels) == 0 {
		scan := NewAllNodesScan(nodeVar)
		if np.Properties != nil {
			return buildPropertySelection(nodeVar, np.Properties, scan)
		}
		return scan
	}

	// Use the first label for the scan; additional labels become Selection operators.
	scan := NewNodeByLabelScan(nodeVar, np.Labels[0])
	var plan LogicalPlan = scan

	// Extra labels: AND-filter via a typed LabelPredicate so the physical
	// builder routes them through the expression evaluator. Opaque-string
	// Selection nodes are evaluated as always-true.
	if len(np.Labels) > 1 {
		extras := make([]string, len(np.Labels)-1)
		copy(extras, np.Labels[1:])
		lp := &ast.LabelPredicate{
			Receiver: &ast.Variable{Name: nodeVar},
			Labels:   extras,
		}
		plan = NewSelectionExpr(lp.String(), lp, plan)
	}

	// Inline property predicates sit above label selections, still below any
	// WHERE predicate — the lowest legal position.
	if np.Properties != nil {
		plan = buildPropertySelection(nodeVar, np.Properties, plan)
	}

	return plan
}

// matchExpandStepBoundWithFromSiblings is the variant of
// matchExpandStepBoundWithFrom that also threads the list of sibling
// relationship variables (already bound by earlier hops in the same
// pattern) into the resulting Expand's SiblingRelVars field — the
// physical builder uses that list to enforce relationship-isomorphism
// (cyphermorphism) per openCypher 9 §3.2.2.
func (t *translator) matchExpandStepBoundWithFromSiblings(rp *ast.RelationshipPattern, to *ast.NodePattern, child LogicalPlan, optional bool, boundVars nameView, fromVar string, hops hopRels) LogicalPlan {
	plan := t.matchExpandStepBoundWithFrom(rp, to, child, optional, boundVars, fromVar, hops.excluded)
	// Walk down through any Selection wrappers (label / property / equality
	// filters added by matchExpandStepBoundWithFrom) to find the underlying
	// Expand and stamp the sibling list on it.
	stampSiblings(plan, hops.siblings.slice())
	return plan
}

// stampSiblings walks a plan subtree looking for the topmost Expand and
// stamps the given sibling relationship variable list on it. Selections
// above the Expand are descended into; everything else stops the walk.
func stampSiblings(plan LogicalPlan, siblings []string) {
	for plan != nil {
		switch p := plan.(type) {
		case *Expand:
			if len(siblings) > 0 {
				// Shared, not copied: the list of the next hop is this one and
				// a name more, and nothing writes to it.
				p.SiblingRelVars = siblings
			}
			return
		case *Selection:
			plan = p.Child
		default:
			return
		}
	}
}

// matchExpandStepBoundWithFrom is the canonical Expand-translation helper. It
// takes fromVar explicitly because relying on firstVar(child) is unreliable
// once child is itself an Expand (whose Vars() lead with the RelVar, often
// the empty string for anonymous relationships).
func (t *translator) matchExpandStepBoundWithFrom(rp *ast.RelationshipPattern, to *ast.NodePattern, child LogicalPlan, optional bool, boundVars nameView, fromVar string, excluded nameView) LogicalPlan {
	relVar := ""
	if rp.Variable != nil {
		relVar = *rp.Variable
	}

	toVar := ""
	if to.Variable != nil {
		toVar = *to.Variable
	}

	// Detect destination rebinding: if toVar is already bound, expand into a
	// synthetic variable and equate it with the existing toVar via Selection.
	destRebinding := false
	syntheticTo := ""
	if boundVars.has(toVar) {
		destRebinding = true
		syntheticTo = t.freshAnonVar() + "_to_" + toVar
	}

	// Detect relationship rebinding: when relVar is already bound (e.g.
	// `WITH a, r MATCH (a)-[r]->(b)`), expand into a synthetic rel
	// variable and equate it with the existing relVar via a Selection.
	// Without this the inner Expand silently overwrites the outer
	// relationship binding with a fresh one, breaking With7 [1].
	// A variable-length hop walks the list the variable holds instead
	// ([VarLengthExpand.ListVar]), which needs no such equality.
	relRebinding := false
	syntheticRel := ""
	if boundVars.has(relVar) {
		relRebinding = true
		syntheticRel = t.freshAnonVar() + "_rel_" + relVar
	}

	dir := relDirection(rp.Direction)
	relTypes := make([]string, len(rp.Types))
	copy(relTypes, rp.Types)

	expandTo := toVar
	if destRebinding {
		expandTo = syntheticTo
	}
	// intoVar records the ALREADY-BOUND destination this hop must land on, so the
	// physical builder can recognise the expand-into case from a field instead of by
	// parsing the `__anon_N_to_<var>` naming convention (#2206). The convention stays
	// (lastSyntheticToFor threads it as the next hop's fromVar), but a planner
	// decision should not hinge on a string suffix.
	intoVar := ""
	if destRebinding {
		intoVar = toVar
	}
	expandRel := relVar
	if relRebinding {
		expandRel = syntheticRel
	}

	// Variable-length expansion (e.g. -[r*1..3]->).
	if rp.Range != nil {
		// Defaults match openCypher 9 §3.2.3.2: omitted lower bound is 1,
		// omitted upper bound is "unbounded". The IR encodes unbounded as
		// math.MaxInt so MaxDepth==0 unambiguously means "exactly 0 hops"
		// (which is a legal — though degenerate — quantifier).
		minDepth := minHops(rp)
		maxDepth := math.MaxInt
		if rp.Range.Max != nil {
			maxDepth = int(*rp.Range.Max)
		}
		vle := NewVarLengthExpand(fromVar, expandRel, relTypes, dir, expandTo, minDepth, maxDepth, child)
		// The relationships in scope — of the pattern's earlier hops, of the
		// clause's preceding paths, and of earlier clauses where the pattern names
		// them again — whose bound edges must NOT be reused inside this VLE step,
		// per the openCypher no-repeated-relationships rule across distinct rel
		// patterns within the same MATCH (Match4 [7], Match5 [27]). They are rel
		// variables only ([planFacts.rels]) so node and path variables never leak
		// into the excluded-edges bitset at exec time.
		//
		// In a correlated path the names of the preceding paths resolve to the
		// outer row's columns; in an arm of a plain Apply they resolve to none and
		// are dropped by the builder, and [Apply.Disjoint] holds the check instead.
		//
		// Shared, not copied, unless the hop's own variable is among them.
		vle.ExcludedRelVars = excluded.slice()
		if excluded.has(expandRel) || excluded.has(relVar) {
			vle.ExcludedRelVars = slices.DeleteFunc(slices.Clone(vle.ExcludedRelVars), func(v string) bool {
				return v == expandRel || v == relVar
			})
		}
		if relRebinding {
			vle.ListVar = relVar
		}
		var plan LogicalPlan = vle
		// Inline property predicate on a variable-length relationship is
		// per-element: `[:T* {year: 1988}]` selects ONLY those VLE paths
		// where every relationship has year=1988. Wrap the property
		// constraint in an `all(__el IN r WHERE __el.<key> = <val>)`
		// list-comprehension all-quantifier, applied after the VLE
		// emission. Without this, the predicate would be applied to the
		// list value itself, surfacing `property access requires Map,
		// Node, or Relationship, got List` (Match4 [5]).
		plan = t.matchApplyVarLengthRelFilter(rp, &ast.Variable{Name: expandRel}, plan)
		plan = t.matchApplyNodeFilter(to, expandTo, plan)
		if destRebinding {
			plan = t.appendEqSelection(toVar, syntheticTo, plan)
		}
		return plan
	}

	var plan LogicalPlan
	if optional {
		plan = NewOptionalExpand(fromVar, expandRel, relTypes, dir, expandTo, child)
	} else {
		exp := NewExpand(fromVar, expandRel, relTypes, dir, expandTo, child)
		exp.IntoVar = intoVar
		plan = exp
	}

	plan = t.matchApplyRelFilter(rp, expandRel, plan)
	plan = t.matchApplyNodeFilter(to, expandTo, plan)
	if destRebinding {
		plan = t.appendEqSelection(toVar, syntheticTo, plan)
	}
	if relRebinding {
		plan = t.appendEqSelection(relVar, syntheticRel, plan)
	}
	return plan
}

// matchApplyRelFilter wraps plan with Selection operators for property
// constraints declared inline on the relationship pattern (e.g. -[r:KNOWS
// {name: 'monkey'}]->). When the relationship variable is anonymous the
// caller in [matchPathPattern]/[matchPathPatternWithArg] has already
// assigned a synthetic name, so relVar is non-empty here whenever
// Properties is non-nil.
func (t *translator) matchApplyRelFilter(rp *ast.RelationshipPattern, relVar string, plan LogicalPlan) LogicalPlan {
	if rp.Properties == nil || relVar == "" {
		return plan
	}
	return buildPropertySelection(relVar, rp.Properties, plan)
}

// matchApplyVarLengthRelFilter wraps plan with a Selection that asserts
// every relationship in a variable-length relationship list satisfies the
// inline property predicate. The predicate is expressed as the
// `all` quantifier over a list comprehension:
//
//	all(__elem IN <rels> WHERE __elem.<key> = <val> AND …)
//
// Without this the predicate would access `.year` on the list itself,
// surfacing `property access requires Map, Node, or Relationship,
// got List` (Match4 [5]).
func (t *translator) matchApplyVarLengthRelFilter(rp *ast.RelationshipPattern, rels ast.Expression, plan LogicalPlan) LogicalPlan {
	if rp.Properties == nil {
		return plan
	}
	ml, ok := rp.Properties.(*ast.MapLiteral)
	if !ok || len(ml.Keys) == 0 {
		// An empty map constrains nothing; the analysis admits no other form.
		return plan
	}
	elem := t.freshAnonVar() + "_vle_elem"
	conj := make([]ast.Expression, len(ml.Keys))
	for i, key := range ml.Keys {
		conj[i] = keyEquals(elem, key, ml.Values[i])
	}
	listComp := &ast.ListComprehension{
		Variable:  elem,
		Source:    rels,
		Predicate: conjunction(conj),
	}
	allCall := &ast.FunctionInvocation{
		Name:       "all",
		Args:       []ast.Expression{listComp},
		Quantifier: true,
	}
	return NewSelectionExpr(allCall.String(), allCall, plan)
}

// appendEqSelection wraps plan in a Selection comparing two variables for
// equality. It is used to enforce the "destination already bound" join
// semantics in matchExpandStepBoundWithFrom: after expanding into a synthetic
// variable the row stream is filtered to keep only rows where the synthetic
// value equals the previously bound value.
func (t *translator) appendEqSelection(boundVar, syntheticVar string, plan LogicalPlan) LogicalPlan {
	eq := &ast.BinaryOp{
		Operator: "=",
		Left:     &ast.Variable{Name: boundVar},
		Right:    &ast.Variable{Name: syntheticVar},
	}
	return NewSelectionExpr(eq.String(), eq, plan)
}

// matchApplyNodeFilter wraps plan with Selection operators for label and
// property constraints declared on the destination node pattern.
//
// Label predicates are expressed as a typed AST LabelPredicate so the
// physical builder evaluates them via expr.Eval rather than treating
// them as an opaque pass-through string (which would silently always
// match, defeating predicates like `OPTIONAL MATCH (n)-[r]-(m:NonExistent)`).
//
// The label is emitted here UNCONDITIONALLY, and [Expand] carries no
// far-endpoint predicate of its own, so at the IR level a destination label is
// always a separate row-at-a-time test. The physical builder may then push a
// LONE such predicate into the traversal instead of building this Selection —
// see cypher/expand_dst_label_plan.go (rmp #2629). The IR shape is deliberately
// left alone by that rewrite: several plan-shape recognisers (the anchor swap,
// the min-label re-anchor, the label intersection) match on this exact
// Selection-over-Expand shape, and changing it here would change what they see.
func (t *translator) matchApplyNodeFilter(np *ast.NodePattern, nodeVar string, plan LogicalPlan) LogicalPlan {
	if len(np.Labels) > 0 {
		labels := make([]string, len(np.Labels))
		copy(labels, np.Labels)
		lp := &ast.LabelPredicate{
			Receiver: &ast.Variable{Name: nodeVar},
			Labels:   labels,
		}
		plan = NewSelectionExpr(lp.String(), lp, plan)
	}
	if np.Properties != nil {
		plan = buildPropertySelection(nodeVar, np.Properties, plan)
	}
	return plan
}
