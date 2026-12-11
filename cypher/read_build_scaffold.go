package cypher

// read_build_scaffold.go — rmp #2693: one heap object for the per-execution
// physical-build scaffolding; rmp #3100: its evaluators are built on first use.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// readBuildScaffold is the set of per-execution objects [Engine.buildReadPhysical]
// needs in order to assemble a physical operator tree, held in ONE heap
// allocation instead of one each.
//
// # Why this exists
//
// The physical tree is rebuilt on every execution of a query, INCLUDING a
// plan-cache hit, and that is not going to change: the tree binds this
// execution's MVCC read view, this execution's parameters and this statement's
// frozen now(), so a tree reused across executions would read at a stale instant
// whose versions the reclamation horizon has already released. What CAN change is
// how much the rebuild allocates.
//
// The node walker, the label resolver, the build options and the label bitmap
// memo have identical lifetimes: every one of them is created at the top of the
// build, is reachable from the finished tree, and dies when the tree does, so
// splitting them across separate objects buys nothing and costs one allocation
// each (rmp #2693, measured with -memprofilerate=1 on bench/contention's
// cypher-read-label-small, "MATCH (n:N) RETURN count(n)").
//
// The subquery and pattern evaluators share that lifetime too, but most
// statements never call them, so they live in [readEvaluators] and are built on
// first use (rmp #3100). Embedded, they made the scaffold 872 B, in the 896 B
// size class; without them it is 632 B, in the 640 B class.
//
// # Why merging them is safe
//
// Merging changes lifetime for nobody. [buildOpts] already holds the evaluators,
// [subqueryEvaluator.bind] already stores the buildOpts back on the evaluator,
// and both evaluators hold the same [lpg.ReadView] the walker and resolver hold
// — so these objects were mutually reachable before this type existed and were
// collected as one group anyway.
//
// # Concurrency
//
// NOT safe for concurrent use, exactly as the objects it holds are not: a
// scaffold belongs to one [Engine.Run] call, which builds and drains one tree on
// one goroutine. The morsel-parallel operators copy the buildOpts per worker
// ([buildOpts.forWorker]) and DECLINE the fusion outright when the predicate
// carries a subquery or pattern predicate, precisely so no two workers share
// these evaluators (rmp #2257).
//
// It is deliberately NOT pooled. Everything in it stays reachable from the
// operator tree for as long as the caller holds the [Result], and a [Result]'s
// lifetime is the caller's — so returning a scaffold to a pool would hand live
// state to the next query on any caller that closed twice or read after Close.
// A wrong plan is worse than a slow one.
type readBuildScaffold struct {
	walker   lpgNodeWalker
	labelSrc lpgLabelResolver
	bopts    buildOpts
	// memo is the label resolver's per-statement bitmap memo (rmp #3011), held
	// here so it costs no allocation of its own. See [labelBitmapMemo].
	memo labelBitmapMemo
	// pairMemo is the statement's CSR pair memo (rmp #3291), held here so it
	// costs no allocation of its own. See [csrPairMemo].
	pairMemo csrPairMemo

	// evals holds the subquery and pattern evaluators. It is nil until a row
	// first evaluates an EXISTS/COUNT subquery, a pattern predicate or a pattern
	// comprehension; see [readBuildScaffold.evaluators]. reg and params are what
	// building them needs and are otherwise unread.
	evals  *readEvaluators
	reg    expr.FunctionRegistry
	params map[string]expr.Value
}

// readEvaluators is the subquery and pattern evaluator pair of one read
// execution, allocated together on first use (rmp #3100).
//
// # Why they are not embedded in the scaffold
//
// Together they are 264 of the scaffold's 872 bytes, and a statement that holds
// no subquery, pattern predicate or pattern comprehension never calls either —
// yet the scaffold is allocated on every execution, plan-cache hits included.
// Embedded, they put the scaffold in the 896 B size class; held behind a pointer
// that only such a statement fills, the scaffold fits the 640 B class and the
// statements that need them pay one extra allocation of the size they used to
// occupy inside it.
type readEvaluators struct {
	subEval subqueryEvaluator
	patEval patternEvaluator
}

// init wires the scaffold for one execution against the read view rv, and
// returns the pointers the build already expects. buildOpts carries the two
// evaluators as [scaffoldSubEval] and [scaffoldPatEval], which build the real
// ones on first use; [readBuildScaffold.bind] must be called with the
// execution's parameters before the tree runs.
func (sc *readBuildScaffold) init(
	ctx context.Context,
	e *Engine,
	rv *lpg.ReadView[string, float64],
	queryReg expr.FunctionRegistry,
) (*lpgNodeWalker, *lpgLabelResolver, *buildOpts) {
	sc.walker.g = rv
	// A pinned snapshot makes every id's visibility fixed for the statement, so
	// the whole-node scan may stream its ids (rmp #3081); see lpgNodeWalker.stream.
	sc.walker.stream = rv.Snapshot() != nil
	sc.labelSrc.g = rv
	sc.labelSrc.eng = e
	sc.labelSrc.ctx = ctx
	// Only at a pinned snapshot does every resolution of a label describe the
	// same instant; a present-time view (a rendering build) re-resolves.
	if rv.Snapshot() != nil {
		sc.labelSrc.memo = &sc.memo
	}
	sc.reg = queryReg
	sc.bopts.subEval = (*scaffoldSubEval)(sc)
	sc.bopts.patEval = (*scaffoldPatEval)(sc)
	sc.bopts.queryCtx = ctx
	sc.bopts.maxCollectItems = e.maxCollectItems
	// A read-only statement at a pinned snapshot observes one state throughout
	// (rmp #2732); a present-time view (a rendering build) does not.
	sc.bopts.pinnedRead = rv.Snapshot() != nil
	// One instant for the whole statement, so the pair and column it resolves
	// may be resolved once (rmp #3291); a present-time view re-resolves.
	if rv.Snapshot() != nil {
		sc.bopts.csrPairMemo = &sc.pairMemo
	}
	return &sc.walker, &sc.labelSrc, &sc.bopts
}

// bind records the execution's parameters for the evaluators (rmp #2507): an
// inner plan is compiled in a scope that resolves them, and the pattern
// evaluator matches inline property maps whose string literals arrive as
// hoisted parameters.
func (sc *readBuildScaffold) bind(params map[string]expr.Value) { sc.params = params }

// evaluators returns the execution's evaluator pair, building it on the first
// call. The wiring is the one the build used when both were embedded: the
// subquery evaluator walks through the scaffold's walker and resolver and
// compiles inner plans against its buildOpts (read when an inner plan is
// compiled, so building it after the outer build returns changes nothing), and
// the pattern evaluator uses the subquery evaluator so an EXISTS { … } inside a
// pattern comprehension is evaluated.
//
// NOT safe for concurrent use, exactly as the evaluators are not: the
// morsel-parallel operators decline any predicate that carries a subquery or a
// pattern (rmp #2257), so only the statement's own goroutine reaches here.
func (sc *readBuildScaffold) evaluators() *readEvaluators {
	if sc.evals != nil {
		return sc.evals
	}
	ev := &readEvaluators{}
	rv := sc.walker.g
	ev.subEval.init(&sc.walker, &sc.labelSrc, sc.reg, rv)
	ev.patEval.init(rv, sc.bopts.maxCollectItems)
	// A bare pattern predicate reaches EvalPattern with no registry, so the
	// property maps it evaluates use the query's (rmp #2913).
	ev.patEval.reg = sc.reg
	// Adjacency-answered count gating (#2232 / #2235, knob added by rmp #2647):
	// the evaluator field is NEGATIVE so that its zero value keeps both rewrites
	// live for an evaluator built outside the engine.
	disabled := !sc.labelSrc.eng.adjacencyCountRewritesEnabled
	ev.subEval.adjacencyCountsDisabled = disabled
	ev.patEval.adjacencyCountsDisabled = disabled
	ev.subEval.bind(sc.params, &sc.bopts)
	ev.patEval.bind(sc.params, &ev.subEval)
	// A pinned read-only statement observes one state throughout, so a pattern
	// predicate's verdict may be reused across its rows (rmp #3344).
	ev.patEval.memoVerdicts = sc.bopts.pinnedRead
	sc.evals = ev
	return ev
}

// scaffoldSubEval is the [expr.SubqueryEvaluator] a read build hands its
// operators: it builds the execution's evaluators on first use and delegates to
// the real subquery evaluator. It is the scaffold itself under another method
// set, so it costs no allocation.
type scaffoldSubEval readBuildScaffold

// EvalExists implements [expr.SubqueryEvaluator].
func (s *scaffoldSubEval) EvalExists(ctx context.Context, sub *ast.ExistsSubquery, row expr.RowContext, params map[string]expr.Value) (expr.Value, error) {
	return (*readBuildScaffold)(s).evaluators().subEval.EvalExists(ctx, sub, row, params)
}

// EvalCount implements [expr.SubqueryEvaluator].
func (s *scaffoldSubEval) EvalCount(ctx context.Context, sub *ast.CountSubquery, row expr.RowContext, params map[string]expr.Value) (expr.Value, error) {
	return (*readBuildScaffold)(s).evaluators().subEval.EvalCount(ctx, sub, row, params)
}

// EvalCountBounded implements [expr.BoundedCountEvaluator].
func (s *scaffoldSubEval) EvalCountBounded(ctx context.Context, sub *ast.CountSubquery, row expr.RowContext, params map[string]expr.Value, limit int64) (expr.Value, error) {
	return (*readBuildScaffold)(s).evaluators().subEval.EvalCountBounded(ctx, sub, row, params, limit)
}

// EvalCollect implements [expr.CollectEvaluator].
func (s *scaffoldSubEval) EvalCollect(ctx context.Context, sub *ast.CollectSubquery, row expr.RowContext, params map[string]expr.Value) (expr.Value, error) {
	return (*readBuildScaffold)(s).evaluators().subEval.EvalCollect(ctx, sub, row, params)
}

// scaffoldPatEval is the [expr.PatternEvaluator] counterpart of
// [scaffoldSubEval].
type scaffoldPatEval readBuildScaffold

// EvalPattern implements [expr.PatternEvaluator].
func (p *scaffoldPatEval) EvalPattern(ctx context.Context, pp *ast.PathPattern, row expr.RowContext, params map[string]expr.Value) (expr.Value, error) {
	return (*readBuildScaffold)(p).evaluators().patEval.EvalPattern(ctx, pp, row, params)
}

// EvalPatternComp implements [expr.PatternEvaluator].
func (p *scaffoldPatEval) EvalPatternComp(ctx context.Context, pc *ast.PatternComprehension, row expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	return (*readBuildScaffold)(p).evaluators().patEval.EvalPatternComp(ctx, pc, row, params, reg)
}

// CountPatternComp implements [expr.PatternCountEvaluator].
func (p *scaffoldPatEval) CountPatternComp(ctx context.Context, pc *ast.PatternComprehension, row expr.RowContext) (expr.Value, bool, error) {
	return (*readBuildScaffold)(p).evaluators().patEval.CountPatternComp(ctx, pc, row)
}

// Compile-time proof that the delegates satisfy every interface the evaluator
// dispatch asserts, the optional ones included: a missing optional method would
// silently disable its fast path rather than fail.
var (
	_ expr.SubqueryEvaluator     = (*scaffoldSubEval)(nil)
	_ expr.BoundedCountEvaluator = (*scaffoldSubEval)(nil)
	_ expr.PatternEvaluator      = (*scaffoldPatEval)(nil)
	_ expr.PatternCountEvaluator = (*scaffoldPatEval)(nil)
)
