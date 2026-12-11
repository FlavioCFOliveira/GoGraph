package ir

import (
	"fmt"
	"math"
	"slices"
	"sort"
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
// Multiple keys produce a chain of SelectionExpr nodes, innermost first.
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
	for i := 0; i < len(ml.Keys); i++ {
		binOp := &ast.BinaryOp{
			Operator: "=",
			Left: &ast.Property{
				Receiver: &ast.Variable{Name: nodeVar},
				Key:      ml.Keys[i],
			},
			Right: ml.Values[i],
		}
		plan = NewSelectionExpr(binOp.String(), binOp, plan)
	}
	return plan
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
	plan, err := t.matchPattern(m.Pattern, child, optional)
	if err != nil {
		return nil, err
	}
	if m.Where != nil {
		plan, err = t.translateExistsPredicate(m.Where.Predicate, plan)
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
		inner, err := t.matchPattern(m.Pattern, nil, false)
		if err != nil {
			return nil, err
		}
		if m.Where != nil {
			inner, err = t.translateExistsPredicate(m.Where.Predicate, inner)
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
	optTag := nextArgTag()
	innerPlan, err := t.optionalInnerPattern(m.Pattern, child, optTag)
	if err != nil {
		return nil, err
	}
	if m.Where != nil {
		innerPlan, err = t.translateExistsPredicate(m.Where.Predicate, innerPlan)
		if err != nil {
			return nil, err
		}
	}
	return NewOptionalApplyWithTag(child, innerPlan, optTag), nil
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
func (t *translator) optionalInnerPattern(pat *ast.Pattern, child LogicalPlan, outerArgTag uint32) (LogicalPlan, error) {
	if pat == nil || len(pat.Paths) == 0 {
		// No paths — the inner subtree is just the Argument leaf so the outer
		// OptionalApply has something to drive (one inner row per outer row).
		return NewArgumentWithTag(childVarSlice(child), outerArgTag), nil
	}

	ctx := newOptionalInnerCtx(child)

	var plan LogicalPlan
	for _, pp := range pat.Paths {
		var err error
		plan, err = t.appendOptionalInnerPath(plan, pp, child, outerArgTag, ctx)
		if err != nil {
			return nil, err
		}
	}

	// Edge case: the inner subtree did NOT consume outerArgTag (e.g. the OPTIONAL
	// MATCH's leading path has no shared variable AND we never wrapped with the
	// Argument leaf). Wrap the whole plan in a CorrelatedApply over an
	// outerArgTag Argument so the OptionalApply has a seam to drive.
	if !ctx.outerArgConsumed {
		outerLeaf := NewArgumentWithTag(childVarSlice(child), outerArgTag)
		plan = NewCorrelatedApplyWithTag(outerLeaf, plan, nextArgTag())
	}

	return plan, nil
}

// optionalInnerCtx threads the mutable bookkeeping that
// optionalInnerPattern accumulates while walking pat.Paths. It is local
// to the translator and never escapes.
type optionalInnerCtx struct {
	outerVars        map[string]struct{}
	innerBound       map[string]struct{}
	outerArgConsumed bool
}

// newOptionalInnerCtx seeds the bookkeeping with the variables bound by
// the outer (child) scope; innerBound starts identical to outerVars
// because any name visible to the outer is also visible to the first
// inner path.
func newOptionalInnerCtx(child LogicalPlan) *optionalInnerCtx {
	outerVars := map[string]struct{}{}
	if child != nil {
		for _, v := range collectAllVars(child) {
			outerVars[v] = struct{}{}
		}
	}
	innerBound := make(map[string]struct{}, len(outerVars))
	for k := range outerVars {
		innerBound[k] = struct{}{}
	}
	return &optionalInnerCtx{outerVars: outerVars, innerBound: innerBound}
}

// appendOptionalInnerPath translates one pp from the OPTIONAL MATCH and
// fuses it into the running plan. The dispatch over first-vs-subsequent
// and shared-with-outer-vs-inner now lives in dedicated helpers.
func (t *translator) appendOptionalInnerPath(
	plan LogicalPlan,
	pp *ast.PathPattern,
	child LogicalPlan,
	outerArgTag uint32,
	ctx *optionalInnerCtx,
) (LogicalPlan, error) {
	if plan == nil {
		leadVar, sharedWithOuter := correlationVar(pp, ctx.outerVars)
		out, err := t.firstOptionalPath(pp, child, outerArgTag, leadVar, sharedWithOuter, ctx)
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

	for _, v := range pathPatternVars(pp) {
		ctx.innerBound[v] = struct{}{}
	}
	return plan, nil
}

// firstOptionalPath handles the first path of the OPTIONAL MATCH.
// When the leading variable is bound by the outer scope, the
// Argument leaf carries outerArgTag directly; otherwise a
// CorrelatedApply over an outerArgTag Argument leaf wraps the path so
// the surrounding OptionalApply still has a seam to drive.
func (t *translator) firstOptionalPath(
	pp *ast.PathPattern,
	child LogicalPlan,
	outerArgTag uint32,
	leadVar string,
	sharedWithOuter bool,
	ctx *optionalInnerCtx,
) (LogicalPlan, error) {
	if sharedWithOuter && !ctx.outerArgConsumed {
		ctx.outerArgConsumed = true
		return t.matchPathPatternWithArg(pp, false, leadVar, outerArgTag, copyVarSet(ctx.innerBound))
	}
	p, err := t.matchPathPattern(pp, false, "", copyVarSet(ctx.innerBound))
	if err != nil {
		return nil, err
	}
	// destRebinding equality selections inside p reference outer-bound
	// variables (e.g. synthetic == b where b is bound by the surrounding
	// MATCH). Inside the inner pipeline those references resolve against
	// inner-only rows that lack outer columns — the equality always
	// returns NULL and the inner emits zero rows. Hoist these Selections
	// OUT of p and re-apply them ON TOP of the plain-Apply concat, where
	// the combined row carries both outer and inner columns and the
	// equality can resolve.
	outerVars := ctx.outerVars
	body, hoisted := peelOuterDestRebinding(p, outerVars)
	// The first path has no shared variable with the outer. Wrap the body
	// with a plain Apply over an Argument leaf carrying the outer vars.
	ctx.outerArgConsumed = true
	argLeaf := NewArgumentWithTag(childVarSlice(child), outerArgTag)
	var plan LogicalPlan = NewApply(argLeaf, body)
	// Re-apply the hoisted Selections on top of the combined row.
	for _, sel := range hoisted {
		plan = NewSelectionExpr(sel.Predicate, sel.PredicateExpr, plan)
	}
	return plan, nil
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
func peelOuterDestRebinding(p LogicalPlan, outerVars map[string]struct{}) (LogicalPlan, []*Selection) {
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
func deepPeelOuterRebindings(p LogicalPlan, outerVars map[string]struct{}, hoisted *[]*Selection) LogicalPlan { // case-per-operator dispatch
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
func selectionReadsOuterVar(sel *Selection, outerVars map[string]struct{}) bool {
	return sel.PredicateExpr != nil && referencesOuterVar(sel.PredicateExpr, outerVars)
}

// referencesOuterVar reports whether e may read a variable in outerVars. It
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
func referencesOuterVar(e ast.Expression, outerVars map[string]struct{}) bool {
	anyRefs := func(es ...ast.Expression) bool {
		for _, x := range es {
			if referencesOuterVar(x, outerVars) {
				return true
			}
		}
		return false
	}
	switch n := e.(type) {
	case nil:
		return false
	case *ast.Variable:
		_, isOuter := outerVars[n.Name]
		return isOuter
	case *ast.Parameter, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BoolLiteral, *ast.OverflowIntLit, *ast.NullLiteral, *ast.StarLiteral:
		return false
	case *ast.Property:
		return anyRefs(n.Receiver)
	case *ast.LabelPredicate:
		return anyRefs(n.Receiver)
	case *ast.SubscriptExpr:
		return anyRefs(n.Expr, n.Index)
	case *ast.SliceExpr:
		return anyRefs(n.Expr, n.From, n.To)
	case *ast.BinaryOp:
		return anyRefs(n.Left, n.Right)
	case *ast.UnaryOp:
		return anyRefs(n.Operand)
	case *ast.FunctionInvocation:
		return anyRefs(n.Args...)
	case *ast.ListLiteral:
		return anyRefs(n.Elements...)
	case *ast.MapLiteral:
		return anyRefs(n.Values...)
	case *ast.ListComprehension:
		return anyRefs(n.Source, n.Predicate, n.Projection)
	case *ast.ReduceExpr:
		return anyRefs(n.Init, n.Source, n.Projection)
	case *ast.CaseExpression:
		if anyRefs(n.Subject, n.ElseExpr) {
			return true
		}
		for _, alt := range n.Alternatives {
			if alt != nil && anyRefs(alt.Condition, alt.Consequent) {
				return true
			}
		}
		return false
	case *ast.MapProjection:
		if anyRefs(n.Subject) {
			return true
		}
		for _, it := range n.Items {
			if it != nil && anyRefs(it.Value) {
				return true
			}
		}
		return false
	default:
		return true
	}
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
	if sharedWithInner {
		tag := nextArgTag()
		p, err := t.matchPathPatternWithArg(pp, false, leadVar, tag, copyVarSet(ctx.innerBound))
		if err != nil {
			return nil, err
		}
		return NewCorrelatedApplyWithTag(plan, p, tag), nil
	}
	p, err := t.matchPathPattern(pp, false, "", copyVarSet(ctx.innerBound))
	if err != nil {
		return nil, err
	}
	return NewApply(plan, p), nil
}

// copyVarSet returns a defensive copy of a variable set.
func copyVarSet(s map[string]struct{}) map[string]struct{} {
	cp := make(map[string]struct{}, len(s))
	for k := range s {
		cp[k] = struct{}{}
	}
	return cp
}

// childVarSlice returns the cumulative set of variables introduced by child
// and every plan in its transitive subtree. Returns nil when child is nil.
//
// Several IR operators (Expand, OptionalExpand, VarLengthExpand) report only
// the variables they themselves introduce in [LogicalPlan.Vars], not their
// child's vars — so a non-recursive `child.Vars()` misses leading-bound
// variables (e.g. the node bound by the lowest NodeByLabelScan beneath a
// chain of Expands). [collectAllVars] descends the whole subtree, deduping.
func childVarSlice(child LogicalPlan) []string {
	if child == nil {
		return nil
	}
	return collectAllVars(child)
}

// collectAllVars returns the deduplicated union of [LogicalPlan.Vars] across
// plan and every plan in its transitive [LogicalPlan.Children] subtree.
//
// This is the correct seed for "what does the outer scope bind" reasoning
// (shared-variable detection in OPTIONAL MATCH and multi-pattern MATCH).
// Order preserves first-seen position to keep diagnostic output stable.
func collectAllVars(plan LogicalPlan) []string {
	if plan == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	var walk func(p LogicalPlan)
	walk = func(p LogicalPlan) {
		if p == nil {
			return
		}
		for _, v := range p.Vars() {
			if v == "" {
				continue
			}
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
		for _, c := range p.Children() {
			walk(c)
		}
	}
	walk(plan)
	return out
}

// matchPattern translates a MATCH Pattern (comma-separated path list) into a
// plan. Comma-separated patterns are joined on shared variables using
// CorrelatedApply when a shared variable is present; otherwise they are
// composed via Apply (Cartesian product).
//
// When child is non-nil (preceding reading clauses already produced a plan),
// child is used as the outer side of the first join, and the first path is
// itself eligible for the shared-variable rewrite against child.Vars().
func (t *translator) matchPattern(pat *ast.Pattern, child LogicalPlan, optional bool) (LogicalPlan, error) {
	if pat == nil || len(pat.Paths) == 0 {
		return child, nil
	}

	var plan LogicalPlan
	boundVars := map[string]struct{}{}
	if child != nil {
		plan = child
		// Use the scope-aware live-output set rather than collectAllVars:
		// after a Projection (WITH a, r) the upstream-only variables (e.g.
		// `b`) are no longer in scope at this point, so the rebinding
		// equality (`b = __anon_0_to_b`) must NOT fire. Without this fix
		// the Selection evaluates Variable{b} against a row whose schema
		// has no `b`, yielding NULL, and the rebinding always rejects —
		// closing the entire second MATCH.
		for v := range liveOutputVars(child) {
			boundVars[v] = struct{}{}
		}
	}
	// Snapshot the outer-scope rel vars (relationship vars bound BEFORE this
	// matchPattern call) that THIS pattern reuses, so VarLengthExpand
	// construction below can wire them into the no-repeated-relationships
	// exclusion set (Match4 [7]). Only the reused ones: relationship
	// uniqueness binds the relationships of one MATCH pattern together, and a
	// reused variable is one of them, but a variable bound by an earlier
	// clause that this pattern does not name is not part of it and may bind
	// the same relationship as any hop here (openCypher 9, MATCH; rmp #2921).
	// Save and restore so nested matchPattern calls do not bleed outer scope
	// into deeper patterns.
	prevOuterRels := t.outerBoundRels
	t.outerBoundRels = reusedOuterRels(liveRelVars(child), pat)
	defer func() { t.outerBoundRels = prevOuterRels }()
	// Reset the per-clause cross-pattern relationship-variable accumulator
	// (save/restore for nested matchPattern calls). It starts empty: the
	// no-repeat-relationship rule binds the comma-separated patterns of THIS
	// MATCH clause together, not against rels from preceding clauses.
	prevClauseRels := t.clausePatternRels
	prevClauseVLERels := t.clauseVLERels
	t.clausePatternRels = map[string]struct{}{}
	t.clauseVLERels = map[string]struct{}{}
	defer func() {
		t.clausePatternRels = prevClauseRels
		t.clauseVLERels = prevClauseVLERels
	}()

	for _, pp := range pat.Paths {
		// Detect whether this path's leading node variable (or, for a
		// shortest-path binding, its trailing endpoint) is already bound by
		// the cumulative plan. When it is, build the path with an Argument leaf
		// re-emitting the outer row, and wrap with CorrelatedApply so the
		// shared variable acts as a join key.
		leadVar, shared := correlationVar(pp, boundVars)

		if plan == nil {
			// First path with no preceding child: build as a standalone subtree.
			p, err := t.matchPathPattern(pp, optional, "", copyVarSet(boundVars))
			if err != nil {
				return nil, err
			}
			plan = p
			for _, v := range pathPatternVars(pp) {
				boundVars[v] = struct{}{}
			}
			t.recordClauseRels(pp)
			continue
		}

		// Pure bound-rel pass-through: when every relationship and named
		// node in the path is already in scope (forwarded by an upstream
		// MATCH/WITH) and no inline filter narrows the match further, the
		// path needs no Scan/Expand — the upstream row already carries
		// every binding the pattern names.
		if isPureBoundRelPath(pp, outputVarSet(plan)) {
			for _, v := range pathPatternVars(pp) {
				boundVars[v] = struct{}{}
			}
			t.recordClauseRels(pp)
			continue
		}

		if shared {
			// Build the path's inner subtree with an Argument leaf carrying a
			// shared tag. The CorrelatedApply node uses the same tag so the
			// physical builder can route the same exec.Argument instance.
			tag := nextArgTag()
			innerPlan, err := t.matchPathPatternWithArg(pp, optional, leadVar, tag, copyVarSet(boundVars))
			if err != nil {
				return nil, err
			}
			plan = NewCorrelatedApplyWithTag(plan, innerPlan, tag)
		} else {
			// No shared variable — fall back to plain Apply (Cartesian product).
			// destRebinding equality selections inside p that reference
			// outer-bound variables would, after the fresh-schema isolation
			// applied by buildOperator's plain-Apply branch, fail to
			// resolve the outer reference (the inner row has only inner
			// columns). Hoist those Selections OUT of p and re-apply them
			// on top of the Apply, where the combined outer||inner row
			// makes the outer reference reachable.
			p, err := t.matchPathPattern(pp, optional, "", copyVarSet(boundVars))
			if err != nil {
				return nil, err
			}
			body, hoisted := peelOuterDestRebinding(p, boundVars)
			var combined LogicalPlan = NewApply(plan, body)
			for _, sel := range hoisted {
				combined = NewSelectionExpr(sel.Predicate, sel.PredicateExpr, combined)
			}
			// Cross-pattern no-repeat-rel: when the inner pattern
			// reuses a rel variable bound by the outer plan, the inner
			// subtree's VLE steps cannot see the outer rel through plain
			// Apply's fresh-schema isolation. Layer a post-Apply
			// Selection above that filters out rows where any inner
			// VLE's traversed edge list contains the outer rel's id
			// (Match4 [7]). The predicate matches on the forward edge
			// positions the VarLengthExpand flat list carries (one per
			// hop triple, stride exec.VLEHopStride), so it is robust to
			// the flat-list encoding details.
			// Outer-scope rels (reused rel variables from preceding
			// MATCH/WITH clauses) PLUS prior comma-separated patterns of
			// THIS MATCH clause: an inner VLE step must not re-traverse the
			// single edge bound to any of them. The clause-pattern rels
			// enforce relationship-isomorphism across the comma boundary
			// (openCypher 9 §3.2.2); they are single-hop Expand rels that
			// live in the outer (left) side of the Apply, so the identity
			// comparison in buildVLENoRepeatRelPredicate addresses them
			// correctly. Single-edge rels only — the predicate compares each
			// element with ONE relationship, so VLE clause rels are skipped
			// here (the VLE-vs-VLE same-edge case is not exercised by the
			// TCK).
			noRepeatRels := keysOf(t.outerBoundRels)
			for _, v := range keysOf(t.clausePatternRels) {
				if _, isVLE := t.clauseVLERels[v]; isVLE {
					continue
				}
				noRepeatRels = append(noRepeatRels, v)
			}
			vleRelVars := collectInnerVLERelVars(body)
			seenPred := map[string]struct{}{}
			for _, outerRel := range noRepeatRels {
				for _, vleRel := range vleRelVars {
					pred := buildVLENoRepeatRelPredicate(outerRel, vleRel)
					key := pred.String()
					if _, dup := seenPred[key]; dup {
						continue
					}
					seenPred[key] = struct{}{}
					combined = NewSelectionExpr(key, pred, combined)
				}
			}
			plan = combined
		}
		for _, v := range pathPatternVars(pp) {
			boundVars[v] = struct{}{}
		}
		t.recordClauseRels(pp)
	}
	return plan, nil
}

// reusedOuterRels returns the members of outer — the relationship variables
// bound before the MATCH clause whose pattern is pat — that pat names as a
// relationship variable again. Those, and only those, take part in the
// relationship uniqueness of pat (rmp #2921).
func reusedOuterRels(outer map[string]struct{}, pat *ast.Pattern) map[string]struct{} {
	out := map[string]struct{}{}
	if len(outer) == 0 || pat == nil {
		return out
	}
	for _, pp := range pat.Paths {
		if pp == nil {
			continue
		}
		for el := pp.Head; el != nil; el = el.Next {
			if rp := el.Relationship; rp != nil && rp.Variable != nil {
				if _, bound := outer[*rp.Variable]; bound {
					out[*rp.Variable] = struct{}{}
				}
			}
		}
	}
	return out
}

// recordClauseRels adds every relationship variable bound by pp (named or
// synthetic, single-hop or variable-length) to the per-clause cross-pattern
// accumulator t.clausePatternRels, and records which of them are VLE rels in
// t.clauseVLERels. matchPattern calls it after each comma-separated path
// pattern so the NEXT pattern's relationship-isomorphism enforcement excludes
// the edges these patterns bind (openCypher 9 §3.2.2). VLE rels are tracked
// separately because they bind a LIST of edges, which the single-edge
// identity predicate cannot address.
func (t *translator) recordClauseRels(pp *ast.PathPattern) {
	if t.clausePatternRels == nil {
		t.clausePatternRels = map[string]struct{}{}
	}
	if t.clauseVLERels == nil {
		t.clauseVLERels = map[string]struct{}{}
	}
	el := pp.Head
	for el != nil {
		if el.Relationship != nil && el.Relationship.Variable != nil {
			if v := *el.Relationship.Variable; v != "" {
				t.clausePatternRels[v] = struct{}{}
				if el.Relationship.Range != nil {
					t.clauseVLERels[v] = struct{}{}
				}
			}
		}
		el = el.Next
	}
}

// clauseSiblingSeed returns the stable-ordered list of single-edge
// relationship variables bound by preceding comma-separated patterns in the
// current MATCH clause. It seeds the within-pattern siblingRels accumulator so
// a plain single-hop Expand excludes those edges (via SiblingRelVars →
// exec.Expand.RelCols), enforcing relationship-isomorphism across the comma
// boundary (openCypher 9 §3.2.2). Variable-length clause rels are excluded
// because the RelCols mechanism addresses a single-edge column, not a list.
func (t *translator) clauseSiblingSeed() []string {
	if len(t.clausePatternRels) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(t.clausePatternRels))
	for v := range t.clausePatternRels {
		if _, isVLE := t.clauseVLERels[v]; isVLE {
			continue
		}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// keysOf returns the keys of a string-set map as a stable-ordered
// slice. Used by the cross-pattern no-repeat-rel post-filter so the
// predicate AST is deterministic across builds.
func keysOf(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// collectInnerVLERelVars walks plan depth-first and returns the names
// of every named relationship variable bound by a VarLengthExpand
// step. Anonymous synthetic rel vars (the `__anon_N` placeholders
// emitted when the pattern declares no rel name) are included so the
// no-repeat-rel post-filter can address every VLE step regardless of
// whether the user named it.
func collectInnerVLERelVars(plan LogicalPlan) []string {
	var out []string
	seen := map[string]struct{}{}
	var walk func(LogicalPlan)
	walk = func(p LogicalPlan) {
		if p == nil {
			return
		}
		if vle, ok := p.(*VarLengthExpand); ok {
			if vle.RelVar != "" {
				if _, ok := seen[vle.RelVar]; !ok {
					seen[vle.RelVar] = struct{}{}
					out = append(out, vle.RelVar)
				}
			}
		}
		for _, c := range p.Children() {
			walk(c)
		}
	}
	walk(plan)
	return out
}

// buildVLENoRepeatRelPredicate constructs the AST predicate
//
//	none(__crp_e_<vleRel> IN <vleRel> WHERE __crp_e_<vleRel> = <outerRel>)
//
// which evaluates to true iff no element of the list bound to `vleRel` is the
// relationship bound to `outerRel`. Relationship equality is identity
// ([expr.RelationshipValue.Equal] compares IDs), the same identity
// relColHolds excludes on inside the operators, so the predicate is exact on a
// multigraph — a parallel relationship between the same two nodes is a
// different relationship and is not excluded (rmp #2915) — and independent of
// the traversal orientation an undirected hop reports in StartID/EndID. When
// `outerRel` is not a single relationship (a relationship list carried from an
// earlier variable-length pattern) no element equals it and nothing is
// excluded; a NULL `outerRel` makes the predicate NULL, as before.
func buildVLENoRepeatRelPredicate(outerRel, vleRel string) ast.Expression {
	eVar := "__crp_e_" + vleRel
	comp := &ast.ListComprehension{
		Variable: eVar,
		Source:   &ast.Variable{Name: vleRel},
		Predicate: &ast.BinaryOp{
			Left:     &ast.Variable{Name: eVar},
			Operator: "=",
			Right:    &ast.Variable{Name: outerRel},
		},
	}
	return &ast.FunctionInvocation{Name: "none", Args: []ast.Expression{comp}}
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
func setPathVarOnVLE(plan LogicalPlan, pathVar string) {
	if plan == nil {
		return
	}
	if vle, ok := plan.(*VarLengthExpand); ok {
		if vle.PathVar == "" {
			vle.PathVar = pathVar
		}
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
		setPathVarOnVLE(child, pathVar)
	}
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
func applyPathVar(pp *ast.PathPattern, plan LogicalPlan) LogicalPlan {
	if pp == nil || pp.Variable == nil || plan == nil {
		return plan
	}
	if pathHasVarLength(pp) {
		setPathVarOnVLE(plan, *pp.Variable)
		return plan
	}
	chain := buildPathChain(pp)
	return NewNamedPath(*pp.Variable, chain, plan)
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
func correlationVar(pp *ast.PathPattern, bound map[string]struct{}) (string, bool) {
	lead := leadingNodeVar(pp)
	if _, ok := bound[lead]; ok {
		return lead, true
	}
	if pp == nil || pp.Shortest == ast.ShortestNone || pp.Head == nil || pp.Head.Next == nil {
		return lead, false
	}
	if to := pp.Head.Next.Node; to != nil && to.Variable != nil {
		if _, ok := bound[*to.Variable]; ok {
			return *to.Variable, true
		}
	}
	return lead, false
}

// isPureBoundRelPath reports whether every relationship in pp is already in
// outputVars (so it was forwarded by an upstream WITH/MATCH) and every node
// in the pattern is anonymous-with-no-filter. Such a path adds no new
// constraints: the upstream row already binds the rel, and the anonymous
// endpoints are trivially satisfied by the rel's actual start/end.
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
//   - any relationship is unnamed, in a variable-length quantifier, or
//     carries an inline type/property predicate,
//   - any node has inline labels, properties, or a non-anonymous
//     variable.
func isPureBoundRelPath(pp *ast.PathPattern, outputVars map[string]struct{}) bool {
	if pp == nil || pp.Head == nil {
		return false
	}
	if pp.Variable != nil {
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
			if el.Relationship.Variable == nil {
				return false
			}
			if _, ok := outputVars[*el.Relationship.Variable]; !ok {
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

// liveOutputVars returns the variables that are actually in scope at the
// top of plan, respecting Projection / EagerAggregation scoping. The
// physical layer's post-projection schema reset deletes upstream-only
// variables; the IR layer must mirror that pruning when deciding whether
// a subsequent MATCH should treat a variable as bound (and emit a
// destination- or relationship-rebinding equality Selection).
//
// Walker semantics:
//   - Projection / EagerAggregation: stop and return the projected names
//     (the operator's own Vars()). Upstream variables NOT among them are
//     no longer in scope.
//   - Passthrough operators (Selection, Sort, Top, Limit, Distinct,
//     NamedPath, Eager, ProduceResults): descend to child. The operator
//     adds no new bindings of its own beyond what child provides.
//   - Subquery-filter operators (SemiApply, AntiSemiApply): return the
//     OUTER side's live outputs only. Their Children() is
//     {Outer, Inner}, but their own Vars() is documented as
//     "only outer variables are visible downstream" (see
//     [SemiApply.Vars] / [AntiSemiApply.Vars]), and openCypher agrees:
//     CIP2015-05-13-EXISTS states that "any variables introduced in an
//     <ExistentialSubquery> are not available outside the subquery
//     context". Walking Inner would leak the subquery's private
//     bindings into the enclosing scope.
//   - RollUpApply: the OUTER side's live outputs plus CollectVar, which
//     mirrors [RollUpApply.Vars] — the pattern-comprehension list is
//     visible downstream, the Inner pattern's own variables are not.
//   - Foreach: the OUTER side's live outputs only, mirroring
//     [Foreach.Vars] ("FOREACH introduces no variable visible after it").
//     The loop variable and everything the body binds are scoped to the
//     body: foreachClause builds Inner as
//     Argument <- Unwind(expr AS loopVar) <- body updating clauses.
//   - Producers (Scan, Expand, OptionalExpand, VarLengthExpand, Argument,
//     Apply, CorrelatedApply, OptionalApply, Unwind, ProcedureCall, …):
//     return the union of self.Vars() and any in-scope child output
//     (because these operators APPEND their own bindings to the
//     upstream row layout).
//
// THE INVARIANT, for whoever adds the next operator: the default branch
// computes self.Vars() ∪ ⋃ liveOutputVars(child), which is correct ONLY for
// operators that forward EVERY child's bindings downstream. Any operator whose
// Vars() drops a child needs its own arm here. That property is enforced
// mechanically, not by review — see TestLiveOutputVarsCoversEveryOperator in
// live_output_vars_scope_test.go, which enumerates every LogicalPlan
// implementation in this package and fails when a new one appears
// unclassified.
func liveOutputVars(plan LogicalPlan) map[string]struct{} { // case-per-operator dispatch
	if plan == nil {
		return nil
	}
	out := map[string]struct{}{}
	switch p := plan.(type) {
	case *Projection:
		for _, v := range p.Vars() {
			if v != "" {
				out[v] = struct{}{}
			}
		}
		return out
	case *EagerAggregation:
		for _, v := range p.Vars() {
			if v != "" {
				out[v] = struct{}{}
			}
		}
		return out
	case *SemiApply:
		// Outer only — the Inner side's bindings are private to the
		// subquery. Without this case the default branch below walks
		// Children(), which includes Inner.
		return liveOutputVars(p.Outer)
	case *AntiSemiApply:
		return liveOutputVars(p.Outer)
	case *RollUpApply:
		out = liveOutputVars(p.Outer)
		if out == nil {
			out = map[string]struct{}{}
		}
		if p.CollectVar != "" {
			out[p.CollectVar] = struct{}{}
		}
		return out
	case *Foreach:
		// Outer only. Foreach.Vars() is Outer.Vars(): the loop variable and
		// the body's bindings are scoped to the body and are not visible
		// after the FOREACH.
		return liveOutputVars(p.Outer)
	case *CallSubquery:
		// The outer side's live outputs and the returned columns. The body's
		// own bindings are private to it (rmp #2046).
		out = liveOutputVars(p.Outer)
		if out == nil {
			out = map[string]struct{}{}
		}
		for _, c := range p.Columns {
			out[c] = struct{}{}
		}
		return out
	case *Selection, *Sort, *Top, *Limit, *Distinct, *Skip, *NamedPath, *Eager, *ProduceResults:
		for _, c := range plan.Children() {
			for k := range liveOutputVars(c) {
				out[k] = struct{}{}
			}
		}
		return out
	default:
		// Producer / appender: union of self Vars() and child live outputs.
		for _, v := range plan.Vars() {
			if v != "" {
				out[v] = struct{}{}
			}
		}
		for _, c := range plan.Children() {
			for k := range liveOutputVars(c) {
				out[k] = struct{}{}
			}
		}
		return out
	}
}

// liveOutputVarSlice returns the variables in scope at the top of plan as a
// slice, in a DETERMINISTIC order, for callers that must build an [Argument]
// rather than test membership.
//
// It is the intersection of [collectAllVars] (which fixes the order:
// first-seen in a pre-order walk) with [liveOutputVars] (which fixes the
// membership: scope-accurate). Deriving membership from the existing walker
// rather than duplicating its operator switch is deliberate — a second copy
// would silently diverge the first time an operator is added to only one of
// them. The intersection is exactly liveOutputVars, because that walker only
// ever returns names some node in the subtree reports from Vars(), and
// collectAllVars unions precisely those.
//
// Order matters because the slice becomes [Argument.Variables], which
// [Explain] renders and the plan-stability tests compare; a map iteration
// order would make the rendered plan differ run to run.
//
// The intersection is only equal to liveOutputVars while every name an arm
// emits also appears in some node's Vars() within the subtree. That holds
// today, but it is not structural: the [RollUpApply] arm is the one that emits
// a name (CollectVar) DIRECTLY rather than via an operator's Vars(), and it is
// safe purely because CollectVar happens to be in [RollUpApply.Vars] too. An
// arm added later that emits a name with no matching Vars() entry would make
// the intersection silently NARROWER than the scope — reintroducing the
// too-narrow failure this helper exists to prevent.
//
// Rather than only detect that, the loop below repairs it: any live name the
// ordered walk did not supply is appended in sorted order. The check is exact
// and free — out is a deduplicated subset of live, so len(out) < len(live) iff
// some live name was missing — and sorting keeps the result deterministic.
// Repairing rather than panicking is deliberate: this runs on the plan-build
// path, and a narrowed correlation set is a silent wrong answer. Note the
// repair does NOT widen the scope: appending the unreachable names makes the
// result exactly liveOutputVars, which is the scope set, never the wider
// collectAllVars set whose use here was the defect in the first place.
func liveOutputVarSlice(plan LogicalPlan) []string {
	if plan == nil {
		return nil
	}
	live := liveOutputVars(plan)
	if len(live) == 0 {
		return nil
	}
	ordered := collectAllVars(plan)
	out := make([]string, 0, len(live))
	for _, v := range ordered {
		if _, ok := live[v]; ok {
			out = append(out, v)
		}
	}
	if len(out) == len(live) {
		return out
	}
	// Some live name was not reachable through collectAllVars. Recover the
	// remainder deterministically so the scope can never be narrowed.
	seen := make(map[string]struct{}, len(out))
	for _, v := range out {
		seen[v] = struct{}{}
	}
	missing := make([]string, 0, len(live)-len(out))
	for v := range live {
		if _, ok := seen[v]; !ok {
			missing = append(missing, v)
		}
	}
	slices.Sort(missing)
	return append(out, missing...)
}

// liveRelVars returns the set of relationship-variable names in scope
// at the top of plan, by walking the same scopes as [liveOutputVars]
// but only collecting RelVars from Expand-family operators. Used by
// VLE construction to populate ExcludedRelVars without dragging node
// or path variables into the exclusion list.
func liveRelVars(plan LogicalPlan) map[string]struct{} {
	out := map[string]struct{}{}
	if plan == nil {
		return out
	}
	switch p := plan.(type) {
	case *Projection:
		// After projection only the projected names remain. We cannot
		// know which projected name was a rel variable without
		// schema-type info, so conservatively descend into the child
		// for rel vars and intersect with the projection's output set.
		live := map[string]struct{}{}
		for _, v := range p.Vars() {
			if v != "" {
				live[v] = struct{}{}
			}
		}
		for _, c := range plan.Children() {
			for r := range liveRelVars(c) {
				if _, ok := live[r]; ok {
					out[r] = struct{}{}
				}
			}
		}
		return out
	case *EagerAggregation:
		live := map[string]struct{}{}
		for _, v := range p.Vars() {
			if v != "" {
				live[v] = struct{}{}
			}
		}
		for _, c := range plan.Children() {
			for r := range liveRelVars(c) {
				if _, ok := live[r]; ok {
					out[r] = struct{}{}
				}
			}
		}
		return out
	}
	switch n := plan.(type) {
	case *Expand:
		if n.RelVar != "" {
			out[n.RelVar] = struct{}{}
		}
	case *OptionalExpand:
		if n.RelVar != "" {
			out[n.RelVar] = struct{}{}
		}
	case *VarLengthExpand:
		if n.RelVar != "" {
			out[n.RelVar] = struct{}{}
		}
	}
	for _, c := range plan.Children() {
		for r := range liveRelVars(c) {
			out[r] = struct{}{}
		}
	}
	return out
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

// appendHopSiblings appends to siblings the relationship variables a hop just
// translated into plan binds, for the cyphermorphism guard of the hops after it.
// That is the hop's own variable and, when that variable was already bound
// (`WITH r MATCH (a)-[r]->(b)<-[:R]-(a)`, or `WITH [r1, r2] AS rs MATCH
// (a)-[rs*]->(b)<-[:R]-(c)`), also the synthetic `__anon_N_rel_<var>` column the
// expansion wrote instead. The outer binding is compared with that column only
// by a Selection that may be hoisted above the scope of the later hops, where
// the outer name resolves to no column, so without the synthetic name a later
// hop could re-use the relationship the bound hop matched — for a fixed hop
// (rmp #2909) as for a variable-length one (rmp #2904).
func appendHopSiblings(siblings []string, plan LogicalPlan, rp *ast.RelationshipPattern) []string {
	siblings = append(siblings, *rp.Variable)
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
			siblings = append(siblings, relVar)
		}
		return siblings
	}
	return siblings
}

// outputVarSet returns the variables exposed by plan as a set.
func outputVarSet(plan LogicalPlan) map[string]struct{} {
	if plan == nil {
		return nil
	}
	vs := plan.Vars()
	out := make(map[string]struct{}, len(vs))
	for _, v := range vs {
		if v != "" {
			out[v] = struct{}{}
		}
	}
	return out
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
func (t *translator) matchPathPattern(pp *ast.PathPattern, optional bool, sharedLeadVar string, boundVars map[string]struct{}) (LogicalPlan, error) {
	if pp == nil || pp.Head == nil {
		return nil, nil
	}
	if boundVars == nil {
		boundVars = map[string]struct{}{}
	}

	// A named shortestPath()/allShortestPaths() binding is translated to a
	// dedicated ShortestPath node rather than the ordinary scan/expand chain
	// (rmp #1692). The leading endpoint is scanned here ("" sharedLeadVar).
	if pp.Shortest != ast.ShortestNone {
		return t.matchShortestPath(pp, optional, "", 0, boundVars)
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
			boundVars[*el.Node.Variable] = struct{}{}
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
	// Seed the accumulator with the single-edge relationship variables bound
	// by PRECEDING comma-separated patterns in this MATCH clause so the first
	// (and every) Expand of this pattern also excludes their edges —
	// relationship-isomorphism applies across the entire MATCH clause, not
	// just within one connected path (openCypher 9 §3.2.2).
	siblingRels := t.clauseSiblingSeed()
	el = el.Next
	for el != nil {
		if el.Relationship != nil && el.Node != nil {
			if el.Node.Variable == nil {
				synth := t.freshAnonVar()
				el.Node.Variable = &synth
			}
			if el.Relationship.Variable == nil {
				synth := t.freshAnonVar()
				el.Relationship.Variable = &synth
			}
			nodeAlreadyBound := false
			if _, ab := boundVars[*el.Node.Variable]; ab {
				nodeAlreadyBound = true
			}
			plan = t.matchExpandStepBoundWithFromSiblings(el.Relationship, el.Node, plan, optional, boundVars, prevNodeVar, siblingRels)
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
			boundVars[*el.Node.Variable] = struct{}{}
			boundVars[*el.Relationship.Variable] = struct{}{}
			siblingRels = appendHopSiblings(siblingRels, plan, el.Relationship)
		}
		el = el.Next
	}
	plan = applyPathVar(pp, plan)
	return plan, nil
}

// matchPathPatternWithArg translates a single PathPattern whose leading node
// is already bound (its variable appears in an outer scope). It places an
// [Argument] leaf at the start of the subtree so the inner pipeline observes
// the outer row, then layers Expand operators on top using sharedLeadVar as
// the source. The Argument's Tag equals argTag so the physical builder routes
// the matching exec.Argument instance from the enclosing CorrelatedApply or
// OptionalApply.
//
// Inline label/property predicates on the leading node still need enforcing,
// since the outer row only guarantees a value of the right NodeID — not a
// matching label or property. They are emitted as Selection operators on top
// of the Argument leaf.
func (t *translator) matchPathPatternWithArg(pp *ast.PathPattern, optional bool, sharedLeadVar string, argTag uint32, boundVars map[string]struct{}) (LogicalPlan, error) {
	if pp == nil || pp.Head == nil {
		return nil, nil
	}
	if boundVars == nil {
		boundVars = map[string]struct{}{}
	}

	// A named shortestPath()/allShortestPaths() binding whose leading endpoint
	// is shared with outer scope: translate to a ShortestPath node with an
	// Argument leaf carrying the shared tag (rmp #1692).
	if pp.Shortest != ast.ShortestNone {
		return t.matchShortestPath(pp, optional, sharedLeadVar, argTag, boundVars)
	}

	el := pp.Head
	if el.Node == nil || el.Node.Variable == nil || *el.Node.Variable != sharedLeadVar {
		return nil, fmt.Errorf("ir: matchPathPatternWithArg called with mismatched shared variable")
	}

	var plan LogicalPlan = NewArgumentWithTag([]string{sharedLeadVar}, argTag)
	boundVars[sharedLeadVar] = struct{}{}
	prevNodeVar := sharedLeadVar

	// Enforce any label/property constraints declared on the leading node.
	// Wrap label predicates in a typed AST node so the physical builder
	// evaluates them via expr.Eval — opaque string predicates fall through
	// to the always-true filter.
	if len(el.Node.Labels) > 0 {
		labels := make([]string, len(el.Node.Labels))
		copy(labels, el.Node.Labels)
		lp := &ast.LabelPredicate{
			Receiver: &ast.Variable{Name: sharedLeadVar},
			Labels:   labels,
		}
		plan = NewSelectionExpr(lp.String(), lp, plan)
	}
	if el.Node.Properties != nil {
		plan = buildPropertySelection(sharedLeadVar, el.Node.Properties, plan)
	}

	// Walk remaining (rel, node) pairs. prevNodeVar threads the previous node's
	// variable name into the next Expand step so its FromVar is correct.
	// Anonymous nodes are assigned a synthetic IR-only variable so a
	// subsequent hop can reference the destination column emitted by the
	// preceding Expand (without a name, fromVar="" forces the next step to
	// scan from an empty schema key and the chain breaks — see Match3 [17]).
	//
	// Seed the accumulator with single-edge relationship variables bound by
	// preceding comma-separated patterns in this MATCH clause so the shared-
	// variable (CorrelatedApply) branch also enforces relationship-
	// isomorphism across the comma boundary (openCypher 9 §3.2.2).
	siblingRels := t.clauseSiblingSeed()
	el = el.Next
	for el != nil {
		if el.Relationship != nil && el.Node != nil {
			if el.Node.Variable == nil {
				synth := t.freshAnonVar()
				el.Node.Variable = &synth
			}
			if el.Relationship.Variable == nil {
				synth := t.freshAnonVar()
				el.Relationship.Variable = &synth
			}
			nodeAlreadyBound := false
			if _, ab := boundVars[*el.Node.Variable]; ab {
				nodeAlreadyBound = true
			}
			plan = t.matchExpandStepBoundWithFromSiblings(el.Relationship, el.Node, plan, optional, boundVars, prevNodeVar, siblingRels)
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
			boundVars[*el.Node.Variable] = struct{}{}
			boundVars[*el.Relationship.Variable] = struct{}{}
			siblingRels = appendHopSiblings(siblingRels, plan, el.Relationship)
		}
		el = el.Next
	}
	plan = applyPathVar(pp, plan)
	return plan, nil
}

// matchShortestPath translates a named shortestPath()/allShortestPaths()
// binding (pp.Shortest != ShortestNone) into a [ShortestPath] IR node. By the
// time sema has run the inner pattern is guaranteed to be exactly one
// relationship between two node patterns (a, b); this builder relies on that
// shape.
//
// The Child plan must produce both endpoint columns. The leading endpoint is
// bound either from outer scope (sharedLeadVar non-empty → an Argument leaf
// carrying argTag, the same mechanism matchPathPatternWithArg uses) or by a
// fresh scan. When sharedLeadVar names the trailing endpoint instead (only it is
// bound outside, rmp #3322) the roles swap: the trailing endpoint is the
// Argument leaf and the leading one is scanned and cross-joined. The trailing
// endpoint is reused when already in boundVars
// (`MATCH (a),(b) MATCH p=shortestPath((a)-[*]-(b))`, the canonical form) and
// otherwise scanned and cross-joined. Inline label/property predicates on
// either endpoint are enforced as Selections so the operator only searches
// between matching anchors.
func (t *translator) matchShortestPath(pp *ast.PathPattern, optional bool, sharedLeadVar string, argTag uint32, boundVars map[string]struct{}) (LogicalPlan, error) {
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
	if sharedLeadVar != "" && sharedLeadVar == toVar && sharedLeadVar != fromVar {
		first, firstVar, second, secondVar = to, toVar, from, fromVar
	}

	// Build the first endpoint's subtree.
	var child LogicalPlan
	if sharedLeadVar != "" {
		// Endpoint shared with outer scope: re-emit the outer row.
		child = NewArgumentWithTag([]string{sharedLeadVar}, argTag)
		boundVars[sharedLeadVar] = struct{}{}
		if len(first.Labels) > 0 {
			child = t.matchApplyNodeLabels(first, firstVar, child)
		}
		if first.Properties != nil {
			child = buildPropertySelection(firstVar, first.Properties, child)
		}
	} else if _, bound := boundVars[firstVar]; bound {
		// Already bound by the cumulative plan but not the shared lead (e.g. a
		// second path in the same MATCH). An Argument leaf with no tag re-emits
		// it; the matchPattern driver wraps us in Apply/CorrelatedApply.
		child = NewArgument([]string{firstVar})
	} else {
		child = t.matchNodeScan(first)
		boundVars[firstVar] = struct{}{}
	}

	// Bind the other endpoint. When already in scope it travels on the row;
	// otherwise scan it and cross-join (Apply) so both columns are present.
	if _, bound := boundVars[secondVar]; !bound {
		secondScan := t.matchNodeScan(second)
		child = NewApply(child, secondScan)
		boundVars[secondVar] = struct{}{}
	} else {
		// Re-enforce inline label/property predicates on the bound endpoint.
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

	return NewShortestPath(
		pp.Shortest == ast.ShortestAll, optional,
		fromVar, toVar, pathVar, relVar, relTypes, dir, minDepth, maxDepth, child,
	), nil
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
func (t *translator) matchExpandStepBoundWithFromSiblings(rp *ast.RelationshipPattern, to *ast.NodePattern, child LogicalPlan, optional bool, boundVars map[string]struct{}, fromVar string, siblings []string) LogicalPlan {
	plan := t.matchExpandStepBoundWithFrom(rp, to, child, optional, boundVars, fromVar)
	// Walk down through any Selection wrappers (label / property / equality
	// filters added by matchExpandStepBoundWithFrom) to find the underlying
	// Expand and stamp the sibling list on it.
	stampSiblings(plan, siblings)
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
				cp := make([]string, len(siblings))
				copy(cp, siblings)
				p.SiblingRelVars = cp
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
func (t *translator) matchExpandStepBoundWithFrom(rp *ast.RelationshipPattern, to *ast.NodePattern, child LogicalPlan, optional bool, boundVars map[string]struct{}, fromVar string) LogicalPlan {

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
	if toVar != "" && boundVars != nil {
		if _, ok := boundVars[toVar]; ok {
			destRebinding = true
			syntheticTo = t.freshAnonVar() + "_to_" + toVar
		}
	}

	// Detect relationship rebinding: when relVar is already bound (e.g.
	// `WITH a, r MATCH (a)-[r]->(b)`), expand into a synthetic rel
	// variable and equate it with the existing relVar via a Selection.
	// Without this the inner Expand silently overwrites the outer
	// relationship binding with a fresh one, breaking With7 [1].
	relRebinding := false
	syntheticRel := ""
	if relVar != "" && boundVars != nil {
		if _, ok := boundVars[relVar]; ok {
			relRebinding = true
			syntheticRel = t.freshAnonVar() + "_rel_" + relVar
		}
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
		minDepth := 1
		maxDepth := math.MaxInt
		if rp.Range.Min != nil {
			minDepth = int(*rp.Range.Min)
		}
		if rp.Range.Max != nil {
			maxDepth = int(*rp.Range.Max)
		}
		vle := NewVarLengthExpand(fromVar, expandRel, relTypes, dir, expandTo, minDepth, maxDepth, child)
		// Collect bound relationship variables in scope at the top of
		// the child plan PLUS outer-scope rels snapshotted by
		// matchPattern at entry. These are foreign rels (from earlier
		// MATCHes or pattern hops) whose bound edges must NOT be reused
		// inside this VLE step, per the openCypher no-repeated-
		// relationships rule across distinct rel patterns within the
		// same MATCH (Match4 [7], Match5 [27]). The filter is rel-only
		// (via [liveRelVars]) so node and path variables never leak
		// into the excluded-edges bitset at exec time.
		seenEx := map[string]struct{}{}
		addExclude := func(v string) {
			if v == "" || v == expandRel || v == relVar {
				return
			}
			if _, ok := seenEx[v]; ok {
				return
			}
			seenEx[v] = struct{}{}
			vle.ExcludedRelVars = append(vle.ExcludedRelVars, v)
		}
		for v := range liveRelVars(child) {
			addExclude(v)
		}
		for v := range t.outerBoundRels {
			addExclude(v)
		}
		// Single-edge relationship variables bound by PRECEDING comma-
		// separated patterns in this MATCH clause: a VLE step must not
		// re-traverse their edges either (relationship-isomorphism across
		// the entire MATCH clause, openCypher 9 §3.2.2). For the shared-
		// variable (CorrelatedApply) build the inner subtree shares the
		// schema, so the name resolves to the outer rel column here; for the
		// plain-Apply build the name resolves to no inner column and is a
		// soft no-op — that case is covered by the post-Apply
		// buildVLENoRepeatRelPredicate in matchPattern instead. VLE clause
		// rels are skipped (a list cannot be excluded by single-edge id).
		for v := range t.clausePatternRels {
			if _, isVLE := t.clauseVLERels[v]; isVLE {
				continue
			}
			addExclude(v)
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
		plan = t.matchApplyVarLengthRelFilter(rp, expandRel, plan)
		plan = t.matchApplyNodeFilter(to, expandTo, plan)
		if destRebinding {
			plan = t.appendEqSelection(toVar, syntheticTo, plan)
		}
		if relRebinding {
			plan = t.appendEqSelection(relVar, syntheticRel, plan)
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
//	all(__elem IN <relVar> WHERE __elem.<key> = <val> AND …)
//
// Without this the predicate would access `.year` on the list itself,
// surfacing `property access requires Map, Node, or Relationship,
// got List` (Match4 [5]).
func (t *translator) matchApplyVarLengthRelFilter(rp *ast.RelationshipPattern, relVar string, plan LogicalPlan) LogicalPlan {
	if rp.Properties == nil || relVar == "" {
		return plan
	}
	ml, ok := rp.Properties.(*ast.MapLiteral)
	if !ok || len(ml.Keys) == 0 {
		// Non-MapLiteral fallback — defer to the per-rel form. Will fail
		// loudly at exec time, matching pre-fix behaviour.
		return buildPropertySelection(relVar, rp.Properties, plan)
	}
	elem := t.freshAnonVar() + "_vle_elem"
	var conj ast.Expression
	for i, key := range ml.Keys {
		if i >= len(ml.Values) {
			break
		}
		eq := &ast.BinaryOp{
			Operator: "=",
			Left: &ast.Property{
				Receiver: &ast.Variable{Name: elem},
				Key:      key,
			},
			Right: ml.Values[i],
		}
		if conj == nil {
			conj = eq
		} else {
			conj = &ast.BinaryOp{Operator: "AND", Left: conj, Right: eq}
		}
	}
	listComp := &ast.ListComprehension{
		Variable:  elem,
		Source:    &ast.Variable{Name: relVar},
		Predicate: conj,
	}
	allCall := &ast.FunctionInvocation{
		Name: "all",
		Args: []ast.Expression{listComp},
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
