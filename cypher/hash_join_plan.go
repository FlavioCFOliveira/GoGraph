package cypher

// hash_join_plan.go — planner trigger for the disconnected-equi-join hash join
// (#1506, increment A of the optimizer-activation design spike, docs/
// optimizer-activation-design.md).
//
// The optimisation replaces the nested-loop Cartesian product that today serves
// a disconnected multi-pattern MATCH joined by an equality predicate:
//
//	MATCH (a:A), (b:B) WHERE a.x = b.y RETURN a, b
//
// which the IR lowers to Selection(a.x = b.y, Apply(scanA, scanB)). The nested
// loop is O(|A|·|B|); the hash join is O(|A|+|B|).
//
// The trigger is STRUCTURAL, not estimate-based: it fires only when a Selection
// directly above a plain (uncorrelated) Apply carries a conjunctive equality
// `L = R` whose two operands resolve to variables on opposite arms of the Apply.
// A true Cartesian product with no equi-join key (e.g. `MATCH (a),(b) RETURN a,
// b`) admits no hash key and keeps the nested-loop plan — a hash join cannot
// help it.
//
// Two guards must hold (see the design spike §2.3, §4):
//
//   - SIZE FLOOR: only worth the hash-build overhead when the build side is
//     non-trivial. The floor is structural-eligibility only here (the operator
//     itself self-selects the smaller side at runtime); the asymptotic win is
//     unconditional for an equi-join, and the constant-factor loss on tiny
//     inputs is bounded by [hashJoinSizeFloor].
//   - RESULT IDENTITY: the hash join produces exactly the multiset the
//     nested-loop product + equi-join filter would, with identical
//     null/type-coercion/NaN semantics for the join key (see exec.HashJoin).
//
// There was a third — ORDER SAFETY, a whole-query IR scan that disabled the
// substitution for the entire query whenever a bare LIMIT/SKIP without ORDER BY
// or an arrival-order aggregation appeared anywhere in the plan. It is gone (rmp
// #2234). The substitution does not merely preserve the multiset, it emits the
// nested loop's row SEQUENCE position for position, so there was nothing for the
// scan to protect: it was rejecting queries over a reordering that cannot happen,
// and those queries silently got the O(n·m) nested loop. The argument is at
// [hashJoinBuildOnLeft] and its empirical half is
// TestHashJoinOrder_SequenceMatchesNestedLoop, which compares full row sequences
// for exactly the shapes the scan used to exclude.
//
// The residual predicate (every conjunct other than the chosen equi-join key)
// is re-applied as an ordinary Filter above the hash join, so the result is
// identical to Selection(fullPredicate, Apply(...)).

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// hashJoinBuildCount counts how many times the planner has substituted a hash
// join for a nested-loop Cartesian product. It is a diagnostic seam read only by
// the in-package differential test to assert the structural trigger actually
// fired (or, under a guard, did not). It is process-global and monotonic; tests
// snapshot it before/after a query rather than resetting it, so concurrent tests
// do not interfere.
var hashJoinBuildCount atomic.Uint64

// hashJoinColumnarBuildCount counts the subset of those substitutions that chose
// the COLUMNAR operator ([exec.ColumnarHashJoin]) over the row-mode one. Like
// [hashJoinBuildCount] it is a diagnostic seam, incremented once per plan build
// (never per row), read only by the in-package differential tests so they can
// prove a case exercises the operator they mean to exercise — the order-preservation
// proof (#2225 part B) has to hold for BOTH operators, and without this the
// row-mode path could silently stop being covered.
var hashJoinColumnarBuildCount atomic.Uint64

// hashJoinSizeFloor is the build-side row-count below which the hash join is not
// worth its build overhead and the nested loop is kept. The asymptotic win
// (O(n+m) vs O(n·m)) is unconditional for an equi-join, but for very small
// inputs the constant factor of materialising a hash table and snapshotting
// rows loses to a tight nested loop. The design spike (§4) suggests ~64 as a
// conservative starting point, validated by the bench gate. The build side
// streams once, so the floor is enforced after the build phase has counted the
// rows: below the floor the operator behaves like the nested loop would have.
//
// NOTE: the runtime operator does not abort below the floor (that would require
// buffering the probe side too); the floor instead governs the *planner's*
// willingness to substitute. Because the structural trigger already restricts
// the substitution to genuine equi-joins where the nested loop is the
// asymptotic worst case, and the differential test proves multiset identity,
// the floor is a performance knob, not a correctness one.
const hashJoinSizeFloor = 64

// equiJoinKey describes a single `L = R` conjunct chosen as the hash-join key:
// outerKey is evaluated against the outer (probe) arm, innerKey against the
// inner (build) arm.
type equiJoinKey struct {
	outerKey ast.Expression
	innerKey ast.Expression
}

// hashJoinMaxPresize bounds the rows that a join takes memory for before it reads them, 1.5 MiB. For more it grows.
const hashJoinMaxPresize = 1 << 16

// nodeKey reads a join key that is one property of a node or a map of the row: that property alone, where the
// evaluation of the expression makes a row context, and a value of the whole node with its labels and all of its
// properties, for each row of the join (rmp #4216). The zero value reads nothing. It is immutable.
type nodeKey struct {
	ps    exec.PagedSource // nil when the variable holds no node
	reads *nodeReads
	prop  string // "" for a key of another form
	col   int
}

// nodeKeyOf returns the nodeKey of e over the rows of schema. It is called while the scope facts of
// bopts are those of the rows.
func nodeKeyOf(e ast.Expression, schema map[string]int, bopts *buildOpts, g *lpg.ReadView[string, float64]) nodeKey {
	p, ok := e.(*ast.Property)
	if !ok {
		return nodeKey{}
	}
	v, ok := p.Receiver.(*ast.Variable)
	if !ok {
		return nodeKey{}
	}
	col, ok := schema[v.Name]
	if !ok {
		return nodeKey{}
	}
	k := nodeKey{prop: p.Key, col: col}
	if ps := pagedOf(g); ps != nil && !isNonNodeVar(v.Name, bopts) {
		k.ps, k.reads = ps, nodeReadsOf(bopts, g)
	}
	return k
}

// node returns the node of row by its id, when the cell holds one.
func (k *nodeKey) node(row exec.Row) (id uint64, ok bool) {
	if k.ps == nil || k.col >= len(row) {
		return 0, false
	}
	v, ok := row[k.col].(expr.IntegerValue)
	return uint64(v), ok
}

// read returns the key of row. ok is false for a cell that is no node by its id, for a node without the
// property and for a map without the key, which the caller evaluates as any other expression.
func (k *nodeKey) read(row exec.Row) (v expr.Value, ok bool, err error) {
	if id, ok := k.node(row); ok {
		return k.reads.reader(k.ps).nodePropertyValue(id, k.prop)
	}
	if k.prop != "" && k.col < len(row) {
		if m, isMap := row[k.col].(expr.MapValue); isMap { // a row of a batch: UNWIND $rows AS r … r.key
			v, ok = m[k.prop]
			return v, ok && v != nil, nil
		}
	}
	return nil, false, nil
}

// readUnboxed returns the key of row as an [exec.BuildKeyFn] does. ok is that of read.
func (k *nodeKey) readUnboxed(row exec.Row) (i int64, v expr.Value, ok bool, err error) {
	id, isNode := k.node(row)
	if !isNode {
		v, ok, err = k.read(row)
		return 0, v, ok, err
	}
	rd := k.reads.reader(k.ps)
	sv, found, _, err := rd.nodePropertyScalar(id, k.prop)
	if err != nil || !found {
		return 0, nil, false, err
	}
	if n, isInt := sv.Int64(); isInt {
		return n, nil, true, nil
	}
	if v, known := scalarToExpr(sv); known {
		return 0, v, true, nil
	}
	v, ok, err = rd.nodePropertyValue(id, k.prop)
	return 0, v, ok, err
}

// tryBuildHashJoin attempts to build an [exec.HashJoin] for a Selection over a
// plain Apply. It returns (op, true, nil) when the structural trigger and all
// guards hold and the operator was built; (nil, false, nil) when the pattern is
// not eligible (the caller then falls back to the normal Selection build); or
// (nil, false, err) on a build error.
//
// On success the returned operator already includes any residual (non-key)
// predicate as a Filter on top, and the shared schema has been populated with
// the combined outer||inner column layout exactly as the plain-Apply build
// would have left it — so downstream operators address columns identically.
func tryBuildHashJoin(
	sel *ir.Selection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || !bopts.hashJoinEnabled {
		return nil, false, nil
	}
	// Need the parsed predicate AST and a plain Apply child.
	if sel.PredicateExpr == nil {
		return nil, false, nil
	}
	apply, ok := sel.Child.(*ir.Apply)
	if !ok {
		return nil, false, nil
	}
	// A graph is required to evaluate property keys against node rows; the
	// lpgNodeWalker carries it (the same requirement the Selection filter has).
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil {
		return nil, false, nil
	}

	// Decompose the predicate into top-level AND conjuncts and find an
	// equi-join conjunct that straddles the two arms.
	conjuncts := splitConjuncts(sel.PredicateExpr)
	keyIdx, key := bopts.joinKey(conjuncts, apply)
	if keyIdx < 0 {
		return nil, false, nil
	}
	// The inner arm of a plan whose outer arm writes must read only after every
	// outer write: the translator places an Eager over such an outer arm (rmp
	// #3732), and the nested loop re-initialises the inner arm per outer row,
	// after that Eager has drained. The hash join initialises its build (inner)
	// arm BEFORE its probe (outer) arm, so the build arm could snapshot the
	// graph before the outer writes ran.
	if bopts.outerArmWrites(apply) {
		return nil, false, nil
	}

	// SIZE FLOOR (§4): skip the hash join when the build arm is trivially small,
	// where the build-table overhead loses to a tight nested loop. The estimate
	// is the EXACT cardinality of the build arm's leading scan (label bitmap
	// cardinality, or total node count for an all-nodes scan) — an upper bound on
	// the rows actually built, computed without touching row data. When the
	// leading scan cannot be classified the floor is treated as not-met (keep the
	// nested loop) so an unanalysable plan never regresses.
	buildRows, ok := estimateLeadingScanRows(apply.Inner, labelSrc)
	if !ok || buildRows < hashJoinSizeFloor {
		return nil, false, nil
	}

	g := lw.g

	// Build the outer (probe) arm into the shared schema, mirroring the
	// plain-Apply build so the combined layout is preserved.
	outerOp, err := buildOperator(apply.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	outerWidth := bopts.columns(schema)
	innerKeyExpr := key.innerKey
	outerKeyExpr := key.outerKey
	// Each key is evaluated on the rows of its own arm, so its plan is made while
	// the scope facts are those of that arm: the outer facts before beginArm, the
	// inner ones before endArm moves them behind the outer columns. Both layouts are
	// frozen at plan-build time (#2645) and only read afterwards, so both are safe to
	// share across the join's parallel workers. Only the names each key can read are
	// bound, each whole (rmp #3326, [nodeRefsUse]).
	probeKeySchema := newRowSchema(columnsFor(schema, outerKeyExpr))
	probeKeyPlan := newRefsRowBindPlan(nil, probeKeySchema, bopts, g, nodeRefsUseFor(bopts, outerKeyExpr))
	probeProp := nodeKeyOf(outerKeyExpr, schema, bopts, g)

	// Build the inner (build) arm with a fresh schema, then merge with the
	// outer offset — identical bookkeeping to the *ir.Apply case in
	// buildOperator (including the bopts metadata column shifts).
	innerSchema := map[string]int{}
	outerFacts := bopts.beginArm()
	// Note: a plain (uncorrelated) Apply's inner ir.Argument leaf is never seeded
	// with outer data — it emits a single empty row per Init (Cartesian). The
	// inner build allocates its own fresh exec.Argument for that leaf, so the
	// build arm drains fully and independently. No correlation wiring is needed.
	innerOp, err := buildOperator(apply.Inner, walker, labelSrc, reg, params, innerSchema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	innerWidth := bopts.columns(innerSchema)
	buildKeySchema := newRowSchema(columnsFor(innerSchema, innerKeyExpr))
	buildKeyPlan := newRefsRowBindPlan(nil, buildKeySchema, bopts, g, nodeRefsUseFor(bopts, innerKeyExpr))
	buildProp := nodeKeyOf(innerKeyExpr, innerSchema, bopts, g)
	bopts.endArm(outerFacts, outerWidth)
	for k, v := range innerSchema {
		schema[k] = v + outerWidth
	}

	buildFn := func(row exec.Row) (expr.Value, error) {
		if v, ok, err := buildProp.read(row); ok || err != nil {
			return v, err
		}
		rc := buildRowCtx(row, buildKeyPlan)
		return evalRow(bopts, innerKeyExpr, rc, params, reg)
	}
	probeFn := func(row exec.Row) (expr.Value, error) {
		if v, ok, err := probeProp.read(row); ok || err != nil {
			return v, err
		}
		rc := buildRowCtx(row, probeKeyPlan)
		return evalRow(bopts, outerKeyExpr, rc, params, reg)
	}

	// The Apply emits outer||inner. Here outer is the probe, inner is the build.
	// Keep that exact column order: probe||build, i.e. buildOnLeft=false.
	//
	// THIS ASSIGNMENT IS THE ORDER-PRESERVATION GUARANTEE (#2225 part B) — see
	// [hashJoinBuildOnLeft]. It is not a performance heuristic and must not become
	// one: pinning build to the INNER arm, never self-selecting the smaller side at
	// runtime, is what makes the emitted sequence row-for-row identical to the
	// nested loop and lets the write path admit the substitution at all.
	//
	// When both arms build to a ChunkProducer (a bare scan on each side — the
	// common disconnected-equi-join shape), prefer the columnar hash join
	// (exec.ColumnarHashJoin, #2105): it drains both children column-major and
	// retains build-side row-ids into a column-major buffer instead of a
	// per-row make(Row)+copy snapshot, a result-identical allocation win. Any
	// non-ChunkProducer arm (an Expand/Filter subtree) keeps the row-mode
	// exec.HashJoin, so existing plans are unchanged (design §6.2).
	hjMB, hjEst := resultByteBudget(bopts)
	var op exec.Operator
	if chj, colOK := exec.NewColumnarHashJoin(innerOp, outerOp, buildFn, probeFn, hashJoinBuildOnLeft); colOK {
		op = chj.WithByteBudget(hjMB, hjEst)
		hashJoinColumnarBuildCount.Add(1)
	} else {
		if _, _, bare := scanLeafNodeVar(apply.Inner); !bare {
			buildRows = 0 // a bound, and the filter or expansion above the scan can keep far fewer or make more
		}
		op = exec.NewHashJoin(innerOp, outerOp, buildFn, probeFn, hashJoinBuildOnLeft).
			WithBuildSide(min(buildRows, hashJoinMaxPresize), func(row exec.Row) (int64, expr.Value, error) {
				if i, v, ok, err := buildProp.readUnboxed(row); ok || err != nil {
					return i, v, err
				}
				v, err := buildFn(row)
				if v == nil {
					v = expr.Null
				}
				return 0, v, err
			}).
			WithByteBudget(hjMB, hjEst)
	}

	if op, err = applyRelDisjoint(op, apply, schema, bopts); err != nil {
		return nil, false, err
	}

	// Re-apply every residual conjunct (all but the chosen key) as a Filter on
	// the combined row, preserving Selection(fullPredicate, …) semantics.
	residual := make([]ast.Expression, 0, len(conjuncts)-1)
	for i, c := range conjuncts {
		if i == keyIdx {
			continue
		}
		residual = append(residual, c)
	}
	if len(residual) > 0 {
		op = buildResidualFilter(op, residual, columnsForAll(schema, residual, nil), g, params, reg, bopts)
	}
	bopts.noteWidth(sel, schema, outerWidth+innerWidth)
	hashJoinBuildCount.Add(1)
	return op, true, nil
}

// buildResidualFilter wraps op with a Filter applying the conjunction of the
// residual predicates against the combined (outer||inner) row.
func buildResidualFilter(
	child exec.Operator,
	residual []ast.Expression,
	schema map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) exec.Operator {
	exprs := residual
	bp := newRowBindPlan(newRowSchema(schema), bopts, g, nil)
	return exec.NewFilter(child, func(row exec.Row) (expr.Value, error) {
		rc := buildRowCtx(row, bp)
		for _, e := range exprs {
			v, err := evalRow(bopts, e, rc, params, reg)
			if err != nil {
				return nil, err
			}
			// Three-valued AND: any non-true conjunct drops the row. Mirrors a
			// chain of Selection operators (each Filter keeps only truthy rows).
			if holds, err := expr.Holds(v); err != nil || !holds {
				return expr.BoolValue(false), err
			}
		}
		return expr.BoolValue(true), nil
	})
}

// joinKey is [findEquiJoinKey] over the variables the two arms of apply bind. Which
// conjunct is the key depends only on the variables the equalities mention, so only
// those are looked up in the arms, through the build's [planIndex]; a predicate with
// no equality reads neither arm.
func (b *buildOpts) joinKey(conjuncts []ast.Expression, apply *ir.Apply) (int, equiJoinKey) {
	var outer, inner map[string]struct{}
	for _, c := range conjuncts {
		if bin, ok := c.(*ast.BinaryOp); !ok || bin.Operator != "=" {
			continue
		}
		x, span := b.indexOf(apply)
		for n := range ast.Walk(c) {
			v, ok := n.(*ast.Variable)
			if !ok {
				continue
			}
			if spanHas(x.binds[v.Name], span.lo, span.mid) {
				outer = addFact(outer, v.Name)
			}
			if spanHas(x.binds[v.Name], span.mid, span.hi) {
				inner = addFact(inner, v.Name)
			}
		}
	}
	if len(outer) == 0 || len(inner) == 0 {
		return -1, equiJoinKey{}
	}
	return findEquiJoinKey(conjuncts, outer, inner)
}

// outerArmWrites reports whether the outer arm of apply holds an updating operator,
// as [ir.ContainsWrite] does.
func (b *buildOpts) outerArmWrites(apply *ir.Apply) bool {
	x, span := b.indexOf(apply)
	return spanHas(x.writes, span.lo, span.mid)
}

// indexOf returns the index that covers apply and the positions of its arms. The
// build meets a chain of clauses from its last Apply down, so the index made for the
// first serves the rest; an Apply it does not cover, that of a subquery body or of a
// rewritten plan, gets an index of its own.
func (b *buildOpts) indexOf(apply *ir.Apply) (*planIndex, planSpan) {
	if b.planIndex != nil {
		if span, ok := b.planIndex.arms[apply]; ok {
			return b.planIndex, span
		}
	}
	b.planIndex = newPlanIndex(apply)
	return b.planIndex, b.planIndex.arms[apply]
}

// spanHas reports whether an ascending list of positions has one in [lo, hi).
func spanHas(positions []int32, lo, hi int32) bool {
	i, _ := slices.BinarySearch(positions, lo)
	return i < len(positions) && positions[i] < hi
}

// splitConjuncts flattens a top-level AND tree into its conjuncts. A non-AND
// expression yields a single-element slice. Only the boolean AND operator is
// split; OR and other operators are opaque (returned whole).
func splitConjuncts(e ast.Expression) []ast.Expression {
	bin, ok := e.(*ast.BinaryOp)
	if !ok || bin.Operator != "AND" {
		return []ast.Expression{e}
	}
	out := splitConjuncts(bin.Left)
	out = append(out, splitConjuncts(bin.Right)...)
	return out
}

// findEquiJoinKey scans conjuncts for the first `L = R` whose two operands
// reference variables on opposite arms of the join (one side only outer, the
// other side only inner). It returns the conjunct index and the oriented key
// (outerKey evaluated on the outer arm, innerKey on the inner arm), or
// (-1, equiJoinKey{}) when no such conjunct exists.
func findEquiJoinKey(conjuncts []ast.Expression, outerVars, innerVars map[string]struct{}) (int, equiJoinKey) {
	for i, c := range conjuncts {
		bin, ok := c.(*ast.BinaryOp)
		if !ok || bin.Operator != "=" {
			continue
		}
		lOuter, lInner := classifySide(bin.Left, outerVars, innerVars)
		rOuter, rInner := classifySide(bin.Right, outerVars, innerVars)
		// Require each operand to reference exactly one arm, and the two
		// operands to reference different arms. An operand that references both
		// arms (or neither, or an unknown variable) disqualifies this conjunct.
		if lOuter && !lInner && rInner && !rOuter {
			return i, equiJoinKey{outerKey: bin.Left, innerKey: bin.Right}
		}
		if lInner && !lOuter && rOuter && !rInner {
			return i, equiJoinKey{outerKey: bin.Right, innerKey: bin.Left}
		}
	}
	return -1, equiJoinKey{}
}

// classifySide reports whether expression e may read an outer variable and whether
// it may read an inner variable. An expression that names neither (e.g. a literal
// or a parameter) reports (false, false). One that holds a pattern or a subquery,
// or a node the walk does not know, reports (true, true): it names variables that
// [exprVarRefs] does not see, and a key is evaluated where only the variables of
// its own arm have a value (rmp #4118).
func classifySide(e ast.Expression, outerVars, innerVars map[string]struct{}) (touchesOuter, touchesInner bool) {
	refs := make(map[string]struct{}, 2)
	if !exprVarRefs(e, refs) {
		return true, true
	}
	for v := range refs {
		if _, ok := outerVars[v]; ok {
			touchesOuter = true
		}
		if _, ok := innerVars[v]; ok {
			touchesInner = true
		}
	}
	return touchesOuter, touchesInner
}

// collectPlanVars returns the deduplicated union of variable names introduced
// by plan and its entire subtree. Several IR operators (Expand, VarLengthExpand)
// report only the variables they themselves introduce in Vars(), so a
// non-recursive scan would miss the leading scan's node variable — hence the
// full descent.
func collectPlanVars(plan ir.LogicalPlan) map[string]struct{} {
	out := make(map[string]struct{})
	var walk func(ir.LogicalPlan)
	walk = func(p ir.LogicalPlan) {
		if p == nil {
			return
		}
		if !passesVarsOn(p) {
			for _, v := range p.Vars() {
				if v != "" {
					out[v] = struct{}{}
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

// passesVarsOn reports whether every variable p.Vars returns is one a child of p
// reports. Vars of such an operator descends the plan, so a walk that visits the
// children anyway must not call it at every level.
func passesVarsOn(p ir.LogicalPlan) bool {
	switch p.(type) {
	case *ir.Apply, *ir.CorrelatedApply, *ir.OptionalApply, *ir.SemiApply, *ir.AntiSemiApply, *ir.Foreach, *ir.MergeActions,
		*ir.Selection, *ir.Sort, *ir.Top, *ir.Limit, *ir.Skip, *ir.Distinct, *ir.Eager, *ir.EntityCheck, *ir.Union, *ir.UnionAll:
		return true
	}
	return false
}

// estimateLeadingScanRows returns the cardinality of the leading scan of an arm
// for a decision that only CHOOSES a plan, descending the leftmost child chain
// to the leaf scan. For a NodeByLabelScan it is [labelCardinalityEstimate]'s
// figure — exact when the O(1) count answers, an O(1) upper bound under MVCC
// churn (rmp #3010) — and it returns (0, false) for an AllNodesScan or any other
// leaf shape (index seek, expand-only subtree, …). The leading scan is itself an
// UPPER bound on the rows the arm builds — subsequent Expands and Selections only
// reduce the count — so an upper bound on it is equally safe for the hash join's
// size floor.
func estimateLeadingScanRows(arm ir.LogicalPlan, labelSrc labelResolverIface) (int, bool) {
	p := arm
	for p != nil {
		switch n := p.(type) {
		case *ir.NodeByLabelScan:
			if labelSrc == nil {
				return 0, false
			}
			return int(labelCardinalityEstimate(labelSrc, n.Label).rows), true
		case *ir.AllNodesScan:
			// An all-nodes scan's count is not available from the label
			// resolver; treat as eligible (a bare disconnected MATCH (a),(b)
			// would not reach here because it has no equi-join key, but a labelled
			// arm joined to an unlabelled one can). Be conservative: require a
			// classifiable count, so an all-nodes build arm does not trigger.
			return 0, false
		default:
			children := p.Children()
			if len(children) == 0 {
				return 0, false
			}
			p = children[0]
		}
	}
	return 0, false
}

// exactLeadingScanRows is [estimateLeadingScanRows] with the EXACT label count, which the
// index nested-loop join compares its seeks with. The count is resolved through
// [labelExactRows] under ctx, so a statement cancelled while it is computed gets
// ctx's error rather than waiting for the MVCC correction (rmp #3010).
func exactLeadingScanRows(ctx context.Context, arm ir.LogicalPlan, labelSrc labelResolverIface) (int, bool, error) {
	p := arm
	for p != nil {
		switch n := p.(type) {
		case *ir.NodeByLabelScan:
			if labelSrc == nil {
				return 0, false, nil
			}
			c, err := labelExactRows(ctx, labelSrc, n.Label)
			if err != nil {
				return 0, false, err
			}
			return int(c), true, nil
		case *ir.AllNodesScan:
			return 0, false, nil
		default:
			children := p.Children()
			if len(children) == 0 {
				return 0, false, nil
			}
			p = children[0]
		}
	}
	return 0, false, nil
}

// shiftApplyMetaColumns shifts the inner-relative column positions recorded in
// bopts metadata maps by outerWidth, for entries added during the inner build.
// It is the exact bookkeeping the *ir.Apply case performs after merging the
// inner schema, factored out so the hash-join path stays byte-identical to it.
func shiftApplyMetaColumns(
	bopts *buildOpts,
	outerWidth int,
	preEdgeKeys, prePathChainKeys, prePathMetaKeys, preVLEKeys map[string]struct{},
	preTripletLen int,
) {
	if bopts == nil {
		return
	}
	for name, info := range bopts.edgeVarMeta {
		if _, was := preEdgeKeys[name]; was {
			continue
		}
		info.srcCol += outerWidth
		info.edgeCol += outerWidth
		info.dstCol += outerWidth
		if info.dirCol >= 0 {
			info.dirCol += outerWidth // -1 means "no column", not column -1
		}
		bopts.edgeVarMeta[name] = info
	}
	for name, info := range bopts.pathVarChain {
		if _, was := prePathChainKeys[name]; was {
			continue
		}
		info.leadingCol += outerWidth
		// Copy before the shift: the entry's steps share their backing array
		// with every scope snapshot ([buildOpts.snapshotScopeFacts],
		// [snapshotBuildState]) and projection closure taken while the arm was
		// built, and none of them may observe the rebase (rmp #3350, as for
		// pathVarMeta in #3311).
		info.steps = slices.Clone(info.steps)
		for i := range info.steps {
			info.steps[i].srcCol += outerWidth
			info.steps[i].edgeCol += outerWidth
			info.steps[i].dstCol += outerWidth
		}
		bopts.pathVarChain[name] = info
	}
	for name, info := range bopts.pathVarMeta {
		if _, was := prePathMetaKeys[name]; was {
			continue
		}
		info.listCol += outerWidth
		// The reconstruction ([buildPathValueFromVLEMeta]) reads the
		// per-segment list columns and the leading-hop triplets, not the
		// legacy listCol, so every one of them is shifted too: leaving them
		// inner-relative made a named variable-length path bound in a plain
		// Apply arm (`WITH 1 AS one MATCH p = (a)-[*2]-(b)`) decode the wrong
		// column and come back as the raw hop list (rmp #3311). Both slices are
		// copied before the shift so no snapshot sharing their backing array
		// observes it.
		info.segments = slices.Clone(info.segments)
		for i := range info.segments {
			info.segments[i].listCol += outerWidth
		}
		info.leadingSteps = slices.Clone(info.leadingSteps)
		for i := range info.leadingSteps {
			info.leadingSteps[i].srcCol += outerWidth
			info.leadingSteps[i].edgeCol += outerWidth
			info.leadingSteps[i].dstCol += outerWidth
		}
		bopts.pathVarMeta[name] = info
	}
	for name, info := range bopts.vleRelMeta {
		if _, was := preVLEKeys[name]; was {
			continue
		}
		info.listCol += outerWidth
		bopts.vleRelMeta[name] = info
	}
	for i := preTripletLen; i < len(bopts.expandTripletSeq); i++ {
		bopts.expandTripletSeq[i].srcCol += outerWidth
		bopts.expandTripletSeq[i].edgeCol += outerWidth
		bopts.expandTripletSeq[i].dstCol += outerWidth
	}
}

// hashJoinBuildOnLeft is the buildOnLeft argument both join operators are
// constructed with, and the invariant that lets a WRITING statement admit the
// hash join without any order guard (rmp #2225 part B).
//
// It is false: the output is probe||build, which is outer||inner, which is the
// column order the Apply being replaced emits. It is a named constant rather
// than a bare `false` at the call site because it is not an incidental argument
// — it is half of the order-preservation guarantee, and the other half (that
// build is ALWAYS apply.Inner) is enforced at the same call site.
//
// # The claim
//
// The hash join's output is row-for-row IDENTICAL to the nested loop it replaces
// — not merely multiset-identical, which is all [HashJoin]'s own doc comment
// claims and all the read path's order-safety scan assumes.
//
// # Why it holds
//
//  1. THE BUILD SIDE IS PINNED BY THE PLANNER, NOT SELECTED AT RUNTIME.
//     [tryBuildHashJoin] is the only construction site for either join operator,
//     and it always passes apply.Inner as build and apply.Outer as probe. Neither
//     [exec.HashJoin] nor [exec.ColumnarHashJoin] contains any code that swaps
//     them; both take the assignment from their constructor and keep it.
//  2. THE PROBE DRIVES THE OUTPUT, IN OUTER ORDER. Both operators emit
//     probe-major: they pull one probe row, drain its bucket to exhaustion, then
//     pull the next. So the outer arm's own emission order is the output's major
//     order — exactly the Apply's.
//  3. WITHIN A PROBE ROW, MATCHES COME OUT IN INNER-SCAN ORDER. Equal keys hash
//     equal, so every row that matches a given probe key lives in ONE bucket, and
//     a bucket is append-only over the build drain — its contents are in inner-scan
//     order. The scan walks the bucket front-to-back, skipping hash collisions with
//     an exact [expr.Value.Equal] check, so the surviving matches are emitted in
//     inner-scan order: the minor order the Apply produces.
//  4. THE DISCARDED ROWS ARE EXACTLY THE NON-MATCHES. Only NULL/NaN keys are
//     dropped before bucketing ([isUnjoinableKey]), and those can never satisfy the
//     equi-join the Selection applies, so the nested loop drops them too.
//
// (1)+(2)+(3)+(4) give the same rows in the same positions. The residual
// predicate is then re-applied above the join, preserving Selection semantics.
//
// # What would break it
//
// Making the operator choose its build side by measured cardinality — the classic
// optimisation, and what the round-4 audit assumed was already happening. Doing
// that would make the substitution order-CHANGING, would reintroduce the need for
// an order guard on the read path, and would make it unusable for a writing
// statement, where `SET` is last-write-wins. If that optimisation is ever wanted,
// the swap must be gated on the write path being absent AND on the read path's
// order-safety scan.
const hashJoinBuildOnLeft = false

// normaliseAggName lowercases and trims an aggregate function name for
// case-insensitive comparison.
func normaliseAggName(name string) string {
	b := make([]byte, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}
