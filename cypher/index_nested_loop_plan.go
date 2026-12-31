package cypher

// index_nested_loop_plan.go — planner trigger and cost gate for the index
// nested-loop join (rmp #2233).
//
// # The plan, and why it needs a gate rather than a preference
//
// A disconnected equi-join whose key varies per outer row has three plans, at
// three costs over a batch of B outer rows against a population of N indexed
// nodes:
//
//	nested loop            Θ(B·N)      — the pre-#1506 plan
//	hash join              Θ(N+B)      — #1506 / #2228
//	index nested-loop join Θ(B·log N)  — this file
//
// The last two do not order. #2228's decision record
// (docs/benchmarks/write-path-hash-join-2026-07-27.md §6) chose the hash join and
// recorded WHY the index nested-loop join was deferred rather than rejected: at
// the bulk-load harness shape (B=5000, N=20000) Θ(N+B) ≈ 25 000 beats
// Θ(B log N) ≈ 71 500, so shipping the seek unconditionally would have REGRESSED
// the 957× that task delivered. At B=500 the arithmetic reverses — 7 150 against
// 20 500 — and small-batch incremental ingest is the common regime.
//
// So the substitution is admitted only where the estimate says it wins. That gate
// is the substance of this change; the operator without it would be a regression
// dressed as an optimisation.
//
// # Why this is a new operator rather than a wider rewrite
//
// #2182's pass (correlated_seek_plan.go) already pushes a bound key into an
// Apply's inner arm so the ordinary seek machinery claims it — but it substitutes
// the key's AST at PLAN time, and therefore declines anything whose value can
// differ per row. That is not a limitation to widen: a plan-time substitution
// cannot express a per-row key at all. The key has to be evaluated at RUN time
// against the current row, which is a physical operator
// ([exec.IndexNestedLoopJoin]) — the same structure Neo4j plans here, an Apply
// over a per-row-parameterised NodeIndexSeek.
//
// # Order safety
//
// None is needed, on either path. The operator emits outer-major and, within an
// outer row, ascending node ids from both its paths — row-for-row identical to the
// nested loop, exactly as [hashJoinBuildOnLeft] establishes for the hash join. A
// writing statement can therefore use it too.

import (
	"context"
	"errors"
	"math"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	sindex "github.com/FlavioCFOliveira/GoGraph/store/index"
)

// indexNestedLoopBuildCount counts how many times the planner has substituted an
// index nested-loop join. Like [hashJoinBuildCount] it is a process-global,
// monotonic diagnostic seam, incremented once per plan build and read only by
// tests, which snapshot it around a query rather than resetting it.
//
// rmp #2233 acceptance criterion 4 requires the chosen plan to be asserted from
// this counter rather than from Engine.Explain: a rendering can agree with the
// planner's intent while the built operator differs, and #2222 found exactly that
// class of divergence in Explain itself.
var indexNestedLoopBuildCount atomic.Uint64

// indexNestedLoopMinPopulation is the inner-population floor below which the seek
// is not attempted at all.
//
// It exists for the same reason [hashJoinSizeFloor] does: below it the asymptotic
// argument stops paying for its constant factor, and the log N term is small
// enough that the gate's arithmetic is dominated by noise. It is also the point
// below which a full label scan is a handful of cache lines.
const indexNestedLoopMinPopulation = 64

// tryBuildIndexNestedLoopJoin attempts to build an [exec.IndexNestedLoopJoin] for
// a Selection over a plain Apply whose equi-join key varies per outer row. It
// returns (op, true, nil) when the structural trigger, the index requirement and
// the cost gate all hold; (nil, false, nil) when the shape is not eligible (the
// caller falls through to the hash join and then to the plain Selection build); or
// (nil, false, err) on a build error.
//
// It must be tried BEFORE [tryBuildHashJoin]: both claim the same structural
// shape, and this one is admitted only in the regime where it is the cheaper of
// the two, so the hash join is the correct fallback for everything it declines.
func tryBuildIndexNestedLoopJoin(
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
	if bopts == nil || !bopts.indexNestedLoopEnabled || idxMgr == nil {
		return nil, false, nil
	}
	if sel.PredicateExpr == nil {
		return nil, false, nil
	}
	apply, ok := sel.Child.(*ir.Apply)
	if !ok || apply.Disjoint != nil {
		// Disjoint names a relationship of the inner arm, which below must be a
		// bare scan; declining keeps the check with the builds that apply it.
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil {
		return nil, false, nil
	}

	// The inner arm must be a bare label scan: that is what makes the population
	// exactly "the nodes an index on (label, property) covers", and what lets the
	// operator's fallback path BE the nested loop's inner arm.
	innerVar, innerLabel, ok := scanLeafNodeVar(apply.Inner)
	// A planner hint on the inner variable (rmp #2165) keeps its own access path:
	// USING SCAN forbids the index, and USING INDEX is served by the seeks.
	if h, _ := bopts.hints.leafHint(innerVar); h != nil {
		return nil, false, nil
	}
	if !ok || innerLabel == "" {
		return nil, false, nil
	}

	conjuncts := splitConjuncts(sel.PredicateExpr)
	keyIdx, key := bopts.joinKey(conjuncts, apply)
	if keyIdx < 0 {
		return nil, false, nil
	}
	// The inner side of the key must be exactly innerVar.<prop>, so the index that
	// covers (innerLabel, prop) is the index that answers the seek. Anything else
	// — a function over the property, arithmetic, a second variable — is not a
	// seekable key.
	propKey, ok := propertyKeyOf(key.innerKey, innerVar)
	if !ok {
		return nil, false, nil
	}
	ps := pagedOf(lw.g)
	if ps == nil {
		return nil, false, nil
	}
	// Most joins have no index, so that is asked first: it reads two names and the
	// registry of the store.
	ctx := bopts.context()
	idx := exec.NewPagedNodeIndex(ps, innerLabel, propKey, nil)
	if !pagedIndexUsable(ctx, ps, idx) {
		return nil, false, nil
	}

	// ── The cost gate ──
	//
	// innerRows is computed under the statement's context, and the label scan's Init
	// reuses it through the statement's memo (rmp #3010, #3011).
	innerRows, ok, err := exactLeadingScanRows(ctx, apply.Inner, labelSrc)
	if err != nil {
		return nil, false, err
	}
	if !ok || innerRows < indexNestedLoopMinPopulation {
		return nil, false, nil
	}
	_, span := bopts.indexOf(apply)
	outerRows, ok := estimateOuterRows(apply.Outer, span.lead, labelSrc, params)
	if !ok {
		// No estimate means no basis to prefer this plan over the hash join that
		// ships today. Decline rather than guess: an unanalysable outer arm is
		// exactly where B could be anything.
		return nil, false, nil
	}
	if !indexNestedLoopWins(outerRows, innerRows) {
		return nil, false, nil
	}
	if !pagedIndexHoldsKeys(ctx, ps, idx) {
		return nil, false, nil
	}
	bopts.handNodes(idx, innerVar, lw.g)

	g := lw.g

	// Build the outer (probe) arm into the shared schema, mirroring the
	// plain-Apply build so the combined layout is preserved — identical
	// bookkeeping to tryBuildHashJoin.
	outerOp, err := buildOperator(apply.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	outerWidth := bopts.columns(schema)
	innerKeyExpr := key.innerKey
	outerKeyExpr := key.outerKey
	// Each key is evaluated on the rows of its own arm, so its plan is made while the
	// scope facts are those of that arm, as in tryBuildHashJoin. Only the names each
	// key can read are bound, each whole (rmp #3326, [nodeRefsUse]).
	probeKeyPlan := newRefsRowBindPlan(nil, newRowSchema(columnsFor(schema, outerKeyExpr)), bopts, g, nodeRefsUseFor(bopts, outerKeyExpr))

	innerSchema := map[string]int{}
	outerFacts := bopts.beginArm()
	// The inner arm is built exactly as the plain-Apply case builds it, and serves
	// the operator's FALLBACK path. A plain Apply's inner arm is uncorrelated, so
	// re-Init'ing it per fallback row restarts it independently — the same contract
	// tryBuildHashJoin relies on for its build drain.
	innerOp, err := buildOperator(apply.Inner, walker, labelSrc, reg, params, innerSchema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	innerWidth := bopts.columns(innerSchema)
	buildKeyPlan := newRefsRowBindPlan(nil, newRowSchema(columnsFor(innerSchema, innerKeyExpr)), bopts, g, nodeRefsUseFor(bopts, innerKeyExpr))
	bopts.endArm(outerFacts, outerWidth)
	for k, v := range innerSchema {
		schema[k] = v + outerWidth
	}

	outerKeyFn := func(row exec.Row) (expr.Value, error) {
		rc := buildRowCtx(row, probeKeyPlan)
		return evalRow(bopts, outerKeyExpr, rc, params, reg)
	}
	innerKeyFn := func(row exec.Row) (expr.Value, error) {
		rc := buildRowCtx(row, buildKeyPlan)
		return evalRow(bopts, innerKeyExpr, rc, params, reg)
	}

	var op exec.Operator = exec.NewIndexNestedLoopJoin(outerOp, innerOp, idx.NumericPoint(), outerKeyFn, innerKeyFn)

	// Re-apply every residual conjunct as a Filter on the combined row, preserving
	// Selection(fullPredicate, …) semantics — the same treatment the hash join
	// gives them.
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
	indexNestedLoopBuildCount.Add(1)
	return op, true, nil
}

// joinKeyBounds are the lower bounds of the values that a seek of the paged index finds by
// key: every number but NaN, every string, both booleans, and the dates and times of each
// kind. Together they leave out the values without an order, lists above all: a list that
// holds a number has no key that the index can seek.
var joinKeyBounds = []sindex.Bound{
	{Value: lpg.Float64Value(math.Inf(-1))},
	{Value: lpg.StringValue("")},
	{Value: lpg.BoolValue(false)},
	{Value: value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: math.MinInt64})},
	{Value: value.TemporalValue(value.Temporal{Kind: value.TemporalDateTime, Seconds: math.MinInt64})},
	{Value: value.TemporalValue(value.Temporal{Kind: value.TemporalLocalDateTime, Seconds: math.MinInt64})},
	{Value: value.TemporalValue(value.Temporal{Kind: value.TemporalTime, Offset: 18 * 3600})},
	{Value: value.TemporalValue(value.Temporal{Kind: value.TemporalLocalTime})},
}

// pagedIndexUsable reports whether the store has the index that idx names and the reader's
// snapshot may use it. A read failure ends the statement ([planReadFailed]).
func pagedIndexUsable(ctx context.Context, ps exec.PagedSource, idx *exec.PagedPropIndex) bool {
	_, ok, err := idx.Resolve(ctx)
	if err != nil && !errors.Is(err, exec.ErrPagedIndexUnavailable) {
		planReadFailed(ps, err)
	}
	return ok && err == nil
}

// pagedIndexHoldsKeys reports whether idx, a usable index, holds a value that a key can seek
// ([joinKeyBounds]).
//
// With [pagedIndexUsable] it is what makes the plan safe to offer, whatever the kind of the join keys, which the
// planner does not know. The first form of this join was offered wherever a numeric index
// existed. For string keys that index was empty, each outer row fell through to a scan of
// the whole label, and the bulk load of #2233 went from 9 ms to 3.3 s at N=16000. The paged
// index holds the values of every kind, so a key finds its nodes, or finds that there are
// none, without a scan. Two cases are left in which it would scan, and both decline: no
// index that the snapshot may use, and an index over a property that holds only lists.
//
// It asks for one entry of each kind until it finds one, so it reads a few pages whatever the
// size of the index. The entry may be an old version: it is evidence for the choice of a
// plan, and no answer rests on it. A read failure ends the statement ([planReadFailed]).
func pagedIndexHoldsKeys(ctx context.Context, ps exec.PagedSource, idx *exec.PagedPropIndex) bool {
	for i := range joinKeyBounds {
		n, _, err := idx.CountRange(ctx, &joinKeyBounds[i], nil, 0)
		if err != nil {
			planReadFailed(ps, err)
			return false
		}
		if n > 0 {
			return true
		}
	}
	return false
}

// indexSeekLevelsPerHashRow is how many btree levels cost what ONE hash-join row
// costs. It is the constant that makes Θ(B·log₂N) and Θ(N+B) comparable, and it
// is measured, not assumed.
//
// #2228's decision record compared the two plans as raw UNIT counts — build rows
// against tree levels — on the implicit assumption that a unit of each costs about
// the same. It does not, and the difference is an order of magnitude. Fitting
// bench/r4audit's TestIndexNestedLoopCrossover at N=20000 (six batch sizes from
// B=500 to B=500000, each plan forced):
//
//	one btree level         ≈  30 ns   — a bounded search inside a cached node
//	one hash build row      ≈ 550 ns   — allocates and copies a whole row
//	one hash probe row      ≈ 450 ns
//
// so a level is worth roughly 1/15 of a row. That single constant explains the
// whole measured table, including the two cells the unit model got backwards: at
// N=20000 it puts 30·log₂N ≈ 429 ns below the 450 ns a probe alone costs, so the
// seek's per-row price is under the hash join's BEFORE the N-row build is counted
// — which is why the seek measured faster at every ratio up to B = 25·N, by 40.2×
// at B=500 and still 1.15× at B=500000.
//
// It is deliberately ONE round number rather than three separate nanosecond
// figures. The absolute times are machine-specific and would rot; the ratio is a
// property of the two algorithms' inner loops (a cache-resident comparison against
// an allocation plus a row copy) and travels much better. Re-derive it with
// TestIndexNestedLoopCrossover before changing it.
const indexSeekLevelsPerHashRow = 15

// indexNestedLoopWins reports whether the seek plan beats the hash join for the
// given estimates.
//
// The comparison is B·log₂N levels against [indexSeekLevelsPerHashRow]·(N+B)
// level-equivalents. It remains a REGIME test rather than a cost model — there is
// no attempt to predict a time — and it stays biased towards the incumbent: ties
// go to the hash join, which is what ships today and which needs no index.
//
// The regime where the hash join wins is real but distant: the seek's advantage
// narrows as B grows (40.2× at B=500 down to 1.15× at B=500000, N=20000) and the
// crossover moves out with the index depth, reaching B ≈ 1.1M for N=80000. This
// gate exists to hold that boundary, and to hold it against a graph deep enough
// that log₂N stops being small — not to second-guess the measured range.
func indexNestedLoopWins(outerRows, innerRows int) bool {
	if outerRows <= 0 || innerRows <= 0 {
		return false
	}
	seekLevels := float64(outerRows) * math.Log2(float64(innerRows))
	hashLevels := indexSeekLevelsPerHashRow * (float64(innerRows) + float64(outerRows))
	return seekLevels < hashLevels
}

// propertyKeyOf returns the property key when e is exactly `nodeVar.<key>`, the
// only inner-side key shape an index can answer.
func propertyKeyOf(e ast.Expression, nodeVar string) (string, bool) {
	prop, ok := e.(*ast.Property)
	if !ok || prop.Key == "" {
		return "", false
	}
	v, ok := prop.Receiver.(*ast.Variable)
	if !ok || v.Name != nodeVar {
		return "", false
	}
	return prop.Key, true
}

// estimateOuterRows estimates B, the number of rows the outer (probe) arm will
// produce. ok is false when no sound estimate is available, which the caller
// treats as "decline the substitution". lead is the leaf arm starts from, which the
// caller has from the [planIndex]: descending to it here would read a chain of clauses
// once per join.
//
// Two sources, and no guessing beyond them:
//
//   - An UNWIND over a parameter. The list's length is EXACT and known at bind
//     time, which is what makes the gate trustworthy for the bulk-load shape this
//     task targets — the batch size is the one number the caller always knows.
//     An UNWIND over a literal list is equally exact.
//   - Otherwise the arm's leading scan cardinality, the same estimate the hash
//     join's size floor uses for its build arm.
//
// An UNWIND whose list is neither (a computed expression, a subquery) has no
// bind-time length, so it returns false rather than substituting a default: a
// wrong B is how this optimisation would become the regression #2228 warned of.
func estimateOuterRows(arm, lead ir.LogicalPlan, labelSrc labelResolverIface, params map[string]expr.Value) (int, bool) {
	if n, ok := unwindRowCount(arm, params); ok {
		return n, true
	}
	return estimateLeadingScanRows(lead, labelSrc)
}

// unwindRowCount returns the exact row count of an UNWIND-rooted arm whose list
// length is known at bind time, multiplied by its child's row count when it has
// one. ok is false for any other shape.
func unwindRowCount(arm ir.LogicalPlan, params map[string]expr.Value) (int, bool) {
	unwind, ok := arm.(*ir.Unwind)
	if !ok {
		return 0, false
	}
	listLen, ok := boundListLength(unwind.ListExpr, params)
	if !ok {
		return 0, false
	}
	// UNWIND fans each input row out into listLen rows. With no child there is one
	// implicit input row.
	if unwind.Child == nil {
		return listLen, true
	}
	childRows, ok := unwindRowCount(unwind.Child, params)
	if !ok {
		return 0, false
	}
	return childRows * listLen, true
}

// boundListLength returns the length of a list expression whose value is known at
// bind time: a parameter holding a list, or a list literal. ok is false for
// anything computed.
func boundListLength(e ast.Expression, params map[string]expr.Value) (int, bool) {
	switch n := e.(type) {
	case *ast.Parameter:
		v, ok := params[n.Name]
		if !ok {
			return 0, false
		}
		lv, ok := v.(expr.ListValue)
		if !ok {
			return 0, false
		}
		return len(lv), true
	case *ast.ListLiteral:
		return len(n.Elements), true
	default:
		return 0, false
	}
}
