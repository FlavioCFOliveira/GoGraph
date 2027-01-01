package cypher

// subquery_eval.go — runtime implementation of [expr.SubqueryEvaluator] that
// bridges expression-level EXISTS { … } / COUNT { … } references to the
// engine's IR translator and physical builder (task-396).
//
// # Overview
//
// EXISTS { … } and COUNT { … } subqueries occur as expressions inside WHERE
// predicates, CASE branches, RETURN projection items, and arbitrarily nested
// composite expressions. They cannot in general be lifted to a top-level
// SemiApply / RollUpApply rewrite because their result is consumed by a
// surrounding scalar or boolean operator. The expression evaluator therefore
// dispatches every subquery occurrence to a [expr.SubqueryEvaluator]
// implementation that:
//
//  1. Builds the subquery's inner plan once per outer query (lazy compilation
//     keyed by the AST pointer);
//  2. For each evaluation, projects the current outer [expr.RowContext] onto
//     the schema layout the inner plan expects, then drives the inner plan
//     end-to-end per openCypher semantics:
//       - EXISTS yields [expr.BoolValue](true) iff the inner plan produces
//         at least one row, BoolValue(false) when zero rows;
//       - COUNT yields [expr.IntegerValue] equal to the exact row count
//         produced by the inner plan (0 on empty).
//
// # Correlation
//
// Outer-scope variables visible to the subquery are projected from the outer
// RowContext into a synthetic Row laid out per the subquery's compiled
// schema. The inner plan's leading [exec.Argument] receives this Row on every
// evaluation (one re-init per outer row, and no Close; see
// [subqueryEvaluator.driveOne]), preserving correlation semantics
// without leaking inner-scope variables back to the outer plan.
//
// # Concurrency
//
// subqueryEvaluator is NOT safe for concurrent use. Each query execution
// constructs its own instance; the engine's Run/RunInTx entry points are
// the natural ownership boundaries.

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	lpg "github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// subqueryEvaluator implements [expr.SubqueryEvaluator] by compiling each
// subquery's AST to a physical operator on first use and reusing the compiled
// pipeline across outer rows. The compiled pipeline's leaf [exec.Argument]
// is seeded with the current outer row before every drive call.
//
// subqueryEvaluator is NOT safe for concurrent use; each engine Run/RunInTx
// invocation owns its own instance.
type subqueryEvaluator struct {
	walker nodeWalkerIface
	labels labelResolverIface
	reg    expr.FunctionRegistry
	g      *lpg.ReadView[string, float64]

	// compiled caches the per-AST compiled subquery so the inner plan is
	// translated and physically built at most once per outer query. The key is
	// the unique AST pointer; the value carries the seedable Argument and the
	// schema layout used to materialise the per-row Row.
	//
	// nil until the first subquery is compiled — see [subqueryEvaluator.init].
	compiled map[ast.Expression]*compiledSubquery

	// degree caches the per-AST degree-rewrite verdict (rmp #2232). A present
	// non-nil value is a recognised degree-answerable pattern that answers from
	// the adjacency instead of driving an inner plan; a present nil value is a
	// pattern already examined and rejected, so the recogniser runs at most once
	// per subquery occurrence rather than once per outer row.
	//
	// nil until the first verdict is recorded — see [subqueryEvaluator.init].
	degree map[ast.Expression]*degreeShape

	// labelledHop caches the per-AST verdict for the labelled single-hop count
	// (rmp #2235). It is a SEPARATE map from degree because it is a separate
	// recogniser: a pattern rejected by one may be accepted by the other, and
	// sharing a cache would conflate the two verdicts.
	//
	// nil until the first verdict is recorded — see [subqueryEvaluator.init].
	labelledHop map[ast.Expression]*labelledHopShape

	// adjacencyCountsDisabled forbids BOTH adjacency-answered rewrites above, so
	// every EXISTS/COUNT subquery drives its compiled inner plan. It is set from
	// [EngineOptions.DisableAdjacencyCountRewrites]; see that field for what the
	// knob is for and why one flag covers two rewrites.
	//
	// The polarity is NEGATIVE so the zero value keeps both rewrites live: an
	// evaluator constructed without an Engine behaves as it did before the knob
	// existed. A nested subquery inherits the setting for free, because
	// [buildOpts.forSubquery] carries THIS evaluator into the child scope.
	adjacencyCountsDisabled bool

	// params is the enclosing query's fully-resolved parameter map, threaded
	// into every inner build (rmp #2507).
	//
	// It is NOT optional and it is not only about `$name`. [parser.StripLiterals]
	// hoists a string literal written inside a MATCH pattern or a WHERE predicate
	// onto an auto-parameter, so `(:Person {name: 'B'})` reaches the planner as
	// `(:Person {name: $«auto_1»})` — including when it is written inside a
	// subquery. Building the inner plan without the map left every such reference
	// unbound, the comparison evaluated to NULL, and the inner Filter dropped rows
	// that should have matched. That is why the defect looked like "only FILTERED
	// subqueries are wrong": a numeric literal is never hoisted, so a numeric
	// filter had always worked.
	params map[string]expr.Value

	// outer is the enclosing query's build options, the source from which each
	// inner plan's SCOPED CHILD is derived by [buildOpts.forSubquery]. It is read,
	// never mutated.
	//
	// Today it is always set: [buildReadPhysical] is the sole construction site and
	// it calls [subqueryEvaluator.bind] immediately. [buildOpts.forSubquery]
	// nonetheless tolerates a nil receiver, so a future construction site that
	// forgets to bind degrades to the pre-#2507 behaviour — an unresolvable
	// subquery predicate — rather than panicking mid-query.
	outer *buildOpts

	// stmtLimit is the resolved [EngineOptions.MaxStatementMemory], 0 without one, and
	// stmtPool the engine's statement memory pool, nil when it tracks nothing.
	stmtLimit int64
	stmtPool  *memtrack.Pool
	// maxRegexSize is the resolved [EngineOptions.MaxRegexSize].
	maxRegexSize int
}

// bind attaches the enclosing query's parameter map and build options to the
// evaluator. It is called once, after the outer [buildOpts] exists, because that
// struct holds a back-pointer to this evaluator (bopts.subEval) and the two
// therefore cannot be constructed in one step.
//
// Passing the outer buildOpts is what gives a NESTED subquery an evaluator: the
// child that [buildOpts.forSubquery] derives carries this same evaluator in its
// subEval field, so nesting recurses to any depth with a fresh scope each time.
func (e *subqueryEvaluator) bind(params map[string]expr.Value, outer *buildOpts) {
	e.params = params
	e.outer = outer
}

// compiledSubquery bundles the runtime state of a single compiled subquery:
// the entry operator, the leaf Argument that receives the per-row seed, and
// the variable→column schema layout used to materialise that seed.
type compiledSubquery struct {
	// op is the pipeline a drive pulls. It is nil for a UNION body that is
	// driven branch by branch — an EXISTS over any UNION, a COUNT over a
	// UNION ALL — and is then never read; see [compiledSubquery.branches].
	op  exec.Operator
	arg *exec.Argument
	// outerVars is the ordered list of outer-scope variables that the inner
	// plan correlates against. Position i in outerVars corresponds to column
	// i in the seed Row that the inner Argument re-emits.
	outerVars []string
	// scalar[i] tells that outerVars[i] is a scalar column of the pipeline, and
	// byValue lists the variables classified by their value on the row the pipeline
	// was compiled for; see [compiledSubquery.fits].
	scalar  []bool
	byValue []int

	// branches holds one compiled pipeline per branch of a UNION body, in
	// document order, each with its OWN seed Argument (rmp #2627). It is nil
	// for a one-branch body. When op is non-nil as well (a COUNT over a
	// de-duplicating UNION), op is the [exec.Union] fold over the branches' ops,
	// arg is nil, and a drive seeds every branch's Argument before Init.
	branches []*compiledSubquery

	// seed is the seed Row every drive of this pipeline rewrites in place
	// (rmp #2616), so a drive allocates no row of its own. Reuse is sound
	// because no inner operator reads the previous outer row after the next
	// [subqueryEvaluator.prepareDrive]: the row is overwritten only before the
	// pipeline's Init, and Init resets every operator's reference to its input.
	seed exec.Row
}

// newSubqueryEvaluator constructs the evaluator for one query run. The caller
// supplies every dependency the subquery's compiled pipeline may need.
func newSubqueryEvaluator(walker nodeWalkerIface, labels labelResolverIface, reg expr.FunctionRegistry, g *lpg.ReadView[string, float64]) *subqueryEvaluator {
	e := &subqueryEvaluator{}
	e.init(walker, labels, reg, g)
	return e
}

// init sets up an evaluator IN PLACE. It exists so a caller that already owns
// storage for one — [readBuildScaffold], which holds the whole per-execution
// build scaffolding in a single heap object — can initialise it without a second
// allocation. [newSubqueryEvaluator] is this plus the allocation.
//
// The three memo maps are NOT created here. They are created on first write, by
// the three sites that write them, because a query with no EXISTS/COUNT
// subquery — which is most queries — never touches any of them, and three empty
// maps cost three heap allocations on every single execution (rmp #2693: 3 of
// the 33 allocations of a read whose plan is "Project ← LabelCountScan", which
// has no subquery at all). Reading a nil map is legal Go and returns the zero
// value with ok == false, which is exactly the "not memoised yet" answer every
// reader already handles; only the writes need the guard. [patternEvaluator]'s
// own labelledHop map has been built this way since rmp #2235, so this is the
// established shape in this package rather than a new one.
func (e *subqueryEvaluator) init(walker nodeWalkerIface, labels labelResolverIface, reg expr.FunctionRegistry, g *lpg.ReadView[string, float64]) {
	e.walker = walker
	e.labels = labels
	e.reg = reg
	e.g = g
}

// EvalExists implements [expr.SubqueryEvaluator]. It drives the compiled
// inner plan against the seeded outer row and reports whether any row was
// produced. The inner plan is closed early once a row is observed.
func (e *subqueryEvaluator) EvalExists(ctx context.Context, sub *ast.ExistsSubquery, row expr.RowContext, _ map[string]expr.Value) (expr.Value, error) {
	// Degree rewrite (#2232): EXISTS over a degree-answerable pattern is
	// "degree > 0", which the adjacency answers without an inner plan. Capped at
	// 1 — the existence question never needs to know the true degree.
	//
	// Only the subquery node is passed: since rmp #2648 the recogniser's view of
	// the body is derived inside the memo by [subqueryRecogniserBody], so BOTH
	// spellings — pattern form and single-MATCH block form — reach the same
	// recogniser. Reading sub.Pattern here is what made the block form
	// structurally unreachable.
	if sh := e.degreeShapeFor(sub, row); sh != nil {
		if n, ok := sh.count(e.g, nil, row, 1); ok {
			degreeRewriteCount.Add(1)
			return expr.BoolValue(n > 0), nil
		}
	}
	// Labelled single hop (#2235): a label on the far node makes the pattern
	// ineligible for the degree rewrite above — in Neo4j too — but it is still
	// one adjacency walk rather than an inner plan. Capped at 1 for the same
	// reason.
	if n, ok := e.countLabelledHop(sub, row, 1); ok {
		return expr.BoolValue(n > 0), nil
	}
	cs, err := e.compileExists(sub, row)
	if err != nil {
		return nil, err
	}
	if cs.branches != nil {
		return e.driveExistsBranches(ctx, cs, row)
	}
	hasRow, err := e.driveOne(ctx, cs, row)
	if err != nil {
		return nil, err
	}
	return expr.BoolValue(hasRow), nil
}

// driveExistsBranches answers EXISTS over a UNION body: true as soon as one
// branch yields a row, false when none does (rmp #2627).
//
// It SHORT-CIRCUITS: a branch after the first one to yield a row is never
// initialised and never pulled, so its work — and any error its evaluation
// would raise — does not happen. UNION and UNION ALL give the same answer here,
// because de-duplication cannot turn a non-empty result empty or an empty one
// non-empty; the branches are therefore driven independently and no
// de-duplication state is built.
func (e *subqueryEvaluator) driveExistsBranches(ctx context.Context, cs *compiledSubquery, row expr.RowContext) (expr.Value, error) {
	for _, b := range cs.branches {
		hasRow, err := e.driveOne(ctx, b, row)
		if err != nil {
			return nil, err
		}
		if hasRow {
			return expr.BoolValue(true), nil
		}
	}
	return expr.BoolValue(false), nil
}

// EvalCount implements [expr.SubqueryEvaluator]. It drives the compiled inner
// plan to completion and counts the rows it emitted. The count is reported as
// an [expr.IntegerValue]; zero rows yield IntegerValue(0).
func (e *subqueryEvaluator) EvalCount(ctx context.Context, sub *ast.CountSubquery, row expr.RowContext, _ map[string]expr.Value) (expr.Value, error) {
	// Degree rewrite (#2232). Uncapped: this entry point owes the caller the
	// true count. A comparison against a literal reaches the bounded form
	// through EvalCountBounded instead, which is where short-circuiting lives.
	//
	// The body's WHERE is still threaded — it is now derived by
	// [subqueryRecogniserBody] inside the memo rather than read from sub here —
	// because an inline WHERE is a Selection neither recogniser can evaluate, and
	// both must refuse the pattern rather than answer it without the predicate
	// (rmp #2242). That holds identically for a block form's `MATCH … WHERE …`
	// since rmp #2648.
	if sh := e.degreeShapeFor(sub, row); sh != nil {
		if n, ok := sh.count(e.g, nil, row, -1); ok {
			degreeRewriteCount.Add(1)
			return expr.IntegerValue(n), nil
		}
	}
	// Labelled single hop (#2235), likewise uncapped here.
	if n, ok := e.countLabelledHop(sub, row, -1); ok {
		return expr.IntegerValue(n), nil
	}
	cs, err := e.compileCount(sub, row)
	if err != nil {
		return nil, err
	}
	if cs.op == nil {
		// A UNION ALL body: the count is the sum of the branches' counts, since
		// UNION ALL keeps every row of every branch (rmp #2627).
		var total int64
		for _, b := range cs.branches {
			n, err := e.driveAll(ctx, b, row)
			if err != nil {
				return nil, err
			}
			total += n
		}
		return expr.IntegerValue(total), nil
	}
	count, err := e.driveAll(ctx, cs, row)
	if err != nil {
		return nil, err
	}
	return expr.IntegerValue(count), nil
}

// EvalCollect implements [expr.CollectEvaluator] (rmp #2047). It drives the
// compiled inner plan to completion and collects the single column the body
// returns into a list, keeping nulls; an empty body yields an empty list.
//
// The list is bounded by the buffering-aggregator element budget
// (EngineOptions.MaxCollectItems), as the collect() aggregate and a pattern
// comprehension are, so a COLLECT over a supernode cannot build an unbounded
// list; exceeding it fails the statement with [funcs.ErrCollectItemsExceeded].
func (e *subqueryEvaluator) EvalCollect(ctx context.Context, sub *ast.CollectSubquery, row expr.RowContext, _ map[string]expr.Value) (expr.Value, error) {
	cs, err := e.compileCollect(sub, row)
	if err != nil {
		return nil, err
	}
	limit := collectItemLimit(rollUpItemsFromBopts(e.outer))
	out := expr.ListValue{}
	if cs.op == nil && cs.branches != nil {
		// A UNION ALL body: the branches' rows in document order (rmp #2627).
		for _, b := range cs.branches {
			if out, err = e.collectAll(ctx, b, row, out, limit); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return e.collectAll(ctx, cs, row, out, limit)
}

// collectItemLimit resolves the EngineOptions.MaxCollectItems encoding: 0
// selects [funcs.DefaultMaxCollectItems], a negative value disables the bound
// (returned as 0), and a positive value is used verbatim.
func collectItemLimit(maxItems int) int {
	switch {
	case maxItems < 0:
		return 0
	case maxItems > 0:
		return maxItems
	default:
		return funcs.DefaultMaxCollectItems
	}
}

// collectAll drives cs to completion and appends the first column of every row
// it emits to out. A compiled COLLECT body always ends in a projection onto its
// one declared column, so that column is the row's first.
func (e *subqueryEvaluator) collectAll(ctx context.Context, cs *compiledSubquery, row expr.RowContext, out expr.ListValue, limit int) (expr.ListValue, error) {
	ended := false
	defer closeUnlessEnded(cs.op, &ended)
	if err := e.prepareDrive(ctx, cs, row); err != nil {
		return nil, err
	}
	var nested expr.NestedElements
	mem := newListMemory(ctx, e)
	defer mem.close()
	for {
		var r exec.Row
		ok, err := cs.op.Next(&r)
		if err != nil {
			return nil, fmt.Errorf("COLLECT inner drive: %w", err)
		}
		if !ok {
			ended = true
			return out, nil
		}
		if limit > 0 && len(out) >= limit {
			return nil, funcs.ErrCollectItemsExceeded
		}
		v := expr.Null
		if len(r) > 0 && r[0] != nil {
			v = r[0]
		}
		if nested.Exceed(v, limit) {
			return nil, funcs.ErrCollectItemsExceeded
		}
		if err := mem.add(v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
}

// compileCollect returns the compiled pipeline for sub, building it on first
// use. A one-branch body is compiled as a one-part UNION ALL, which makes
// [ir.TranslateSubquery] keep its [ir.ProduceResults]; [compileBranch] then
// projects the pipeline onto exactly the declared column, which is what
// [subqueryEvaluator.collectAll] reads. A de-duplicating UNION body is combined
// across branches, as COUNT's is.
func (e *subqueryEvaluator) compileCollect(sub *ast.CollectSubquery, row expr.RowContext) (*compiledSubquery, error) {
	if cs, ok := e.compiled[sub]; ok && cs.fits(row) {
		return cs, nil
	}
	body := sub.Query
	if single, ok := body.(*ast.SingleQuery); ok {
		body = &ast.MultiQuery{Parts: []*ast.SingleQuery{single}, All: true, Pos: single.Pos, EndPos: single.EndPos}
	}
	cs, err := e.compileSubAST(body, row, true)
	if err != nil {
		return nil, fmt.Errorf("compile COLLECT subquery: %w", err)
	}
	if e.compiled == nil {
		e.compiled = make(map[ast.Expression]*compiledSubquery)
	}
	e.compiled[sub] = cs
	return cs, nil
}

// compileExists returns the compiled pipeline for sub, building it on first
// use. The current outer RowContext is used solely to enumerate the
// correlation variable set the inner plan will see; subsequent evaluations
// reuse the same compiled pipeline regardless of the outer row's contents.
func (e *subqueryEvaluator) compileExists(sub *ast.ExistsSubquery, row expr.RowContext) (*compiledSubquery, error) {
	if cs, ok := e.compiled[sub]; ok && cs.fits(row) {
		return cs, nil
	}
	innerAST := existsToQuery(sub)
	cs, err := e.compileSubAST(innerAST, row, false)
	if err != nil {
		return nil, fmt.Errorf("compile EXISTS subquery: %w", err)
	}
	if e.compiled == nil {
		e.compiled = make(map[ast.Expression]*compiledSubquery)
	}
	e.compiled[sub] = cs
	return cs, nil
}

// compileCount returns the compiled pipeline for sub, building it on first
// use. See [compileExists] for the schema convention.
func (e *subqueryEvaluator) compileCount(sub *ast.CountSubquery, row expr.RowContext) (*compiledSubquery, error) {
	if cs, ok := e.compiled[sub]; ok && cs.fits(row) {
		return cs, nil
	}
	innerAST := countToQuery(sub)
	cs, err := e.compileSubAST(innerAST, row, true)
	if err != nil {
		return nil, fmt.Errorf("compile COUNT subquery: %w", err)
	}
	if e.compiled == nil {
		e.compiled = make(map[ast.Expression]*compiledSubquery)
	}
	e.compiled[sub] = cs
	return cs, nil
}

// compileSubAST is the common compile pipeline for EXISTS and COUNT. It
// translates innerAST to an [ir.LogicalPlan] rooted at a synthetic Argument
// leaf carrying the outer-scope correlation variables, then physically builds
// the plan into an [exec.Operator].
//
// A UNION body is compiled branch by branch; see [subqueryEvaluator.compileUnion].
// combine is true for COUNT, which needs a de-duplicating UNION's rows combined
// across branches; EXISTS passes false because it never needs them combined.
func (e *subqueryEvaluator) compileSubAST(innerAST ast.Query, row expr.RowContext, combine bool) (*compiledSubquery, error) {
	// Collect the outer-scope variables in deterministic order. Stable order
	// matters: column i in the seed Row must map to the same variable on every
	// drive call.
	outerVars := outerVarsFromRow(row)
	cs, err := e.compileSubASTVars(innerAST, outerVars, outerScalars(row, outerVars), combine)
	if err != nil {
		return nil, err
	}
	for i, v := range outerVars {
		if _, known := row.SlotScalar(v); !known {
			cs.byValue = append(cs.byValue, i)
		}
	}
	return cs, nil
}

// compileSubASTVars is [subqueryEvaluator.compileSubAST] for a caller that has
// already enumerated the correlation variables, in sorted order: the
// projection-position Apply lift (rmp #3197), which seeds the pipeline from an
// outer row rather than from a [expr.RowContext].
//
// scalar[i] reports that outerVars[i] is a scalar column of the outer scope.
// The inner build registers it as a scalar column of its own, so an integer
// seeded for it is read as the number it is, never upgraded to the node whose
// id it happens to equal (rmp #3532, FINDING 5773).
func (e *subqueryEvaluator) compileSubASTVars(innerAST ast.Query, outerVars []string, scalar []bool, combine bool) (*compiledSubquery, error) {
	// Build the inner plan with an Argument leaf carrying the correlation
	// vars. The Argument's Tag is shared with the seed exec.Argument we
	// register under argByTag below so the physical builder routes the seed
	// instance to the IR leaf.
	tag := ir.NextArgTag()
	translate := ir.TranslateSubquery
	if e.outer != nil && e.outer.deleteNodeVars != nil {
		translate = ir.TranslateSubqueryAfterDelete
	}
	innerPlan, err := translate(innerAST, outerVars, tag)
	if err != nil {
		return nil, fmt.Errorf("translate inner: %w", err)
	}
	if err := e.admitPlan(innerPlan, len(outerVars)); err != nil {
		return nil, err
	}
	var cs *compiledSubquery
	switch innerPlan.(type) {
	case *ir.Union, *ir.UnionAll:
		cs, err = e.compileUnion(innerPlan, outerVars, scalar, tag, combine)
	default:
		cs, err = e.compileBranch(innerPlan, outerVars, scalar, tag)
	}
	if err != nil {
		return nil, err
	}
	return cs, nil
}

// admitPlan charges the memory the plan of a subquery holds for its length to the
// statement, once: the pipeline is reused for every row.
func (e *subqueryEvaluator) admitPlan(plan ir.LogicalPlan, outerWidth int) error {
	bytes := planMemory(plan, outerWidth)
	if bytes < planMemoryAccounted {
		return nil
	}
	if err := checkPlanMemory(bytes, planMemoryLimit(e.stmtLimit)); err != nil {
		return err
	}
	if e.outer == nil {
		return nil
	}
	return chargePlan(e.outer.queryCtx, bytes)
}

// fits reports whether the pipeline, compiled for another row, serves row. A variable
// the plan does not classify, such as that of a list comprehension, may hold a node
// on one row and a number on the next, and the two build different columns
// (rmp #3843).
func (cs *compiledSubquery) fits(row expr.RowContext) bool {
	for _, i := range cs.byValue {
		v, _ := row.Get(cs.outerVars[i])
		if _, isInt := v.(expr.IntegerValue); isInt != cs.scalar[i] {
			return false
		}
	}
	return true
}

// seedValue is the form the value v of a correlation variable has in a seed row.
//
// A node seeds as its id: the inner pipeline materialises a node it reads from the id
// itself. In a scalar column, where an integer is a number, it seeds as the value
// (rmp #3843). A relationship seeds as the value: the body's scope carries none of the
// outer pattern's relationship metadata, so an id would be a number there, equal to
// no relationship a hop crosses (rmp #3202, #3842).
func seedValue(v expr.Value, scalar bool) expr.Value {
	switch t := v.(type) {
	case expr.NodeValue:
		if scalar || t.Deleted { // the id of a deleted node resolves to nothing
			return t
		}
	case expr.RelationshipValue:
		return t
	case *expr.LazyRelationshipValue:
		// It may be drawn from a pooled arena that is recycled after the row, so
		// its identity is copied. That is all a body can ask of it: the scalar-use
		// analysis loads in full every relationship a body expression reads.
		return expr.RelationshipValue{ID: t.ID(), Type: t.RelType()}
	}
	return downgradeForRow(v)
}

// compileBranch physically builds one translated subquery pipeline rooted at an
// Argument leaf carrying tag. A [ir.ProduceResults] root — a branch of a UNION
// body — is built as its child and then projected onto exactly its declared
// columns, so every branch emits rows of the same shape in the same column
// order, which is what a de-duplicating UNION compares.
func (e *subqueryEvaluator) compileBranch(innerPlan ir.LogicalPlan, outerVars []string, scalar []bool, tag uint32) (*compiledSubquery, error) {
	var cols []string
	if pr, ok := innerPlan.(*ir.ProduceResults); ok {
		cols = pr.Columns
		innerPlan = pr.Child
	}

	// Build the physical pipeline. Pre-register the seed Argument so the
	// IR Argument leaf carrying tag resolves to the same exec.Argument
	// instance.
	seed := exec.NewArgument()
	argByTag := map[uint32]*exec.Argument{tag: seed}
	schema := make(map[string]int, len(outerVars))
	for i, v := range outerVars {
		schema[v] = i
	}

	// The inner build receives the enclosing query's PARAMETERS and a SCOPED CHILD
	// of its build options (rmp #2507). Both were nil before, and both had to
	// change together: the parameter map is what makes a hoisted or user-supplied
	// literal resolve, and the child buildOpts is what makes an inner relationship
	// variable hydrate and a nested subquery or pattern predicate find its
	// evaluator. See [buildOpts.forSubquery] for what the child carries and, more
	// importantly, for what it must not.
	opts := e.outer.forSubquery()
	for i, v := range outerVars {
		if scalar[i] {
			if opts.scalarCols == nil {
				opts.scalarCols = make(map[string]struct{}, len(outerVars)-i)
			}
			opts.scalarCols[v] = struct{}{}
		}
	}
	op, err := buildOperator(innerPlan, e.walker, e.labels, e.reg, e.params, schema, nil, opts.procReg, argByTag, opts)
	if err != nil {
		return nil, fmt.Errorf("build inner operator: %w", err)
	}
	if cols != nil {
		if op, _, err = wrapWithColumnPassthrough(op, cols, schema, opts); err != nil {
			return nil, fmt.Errorf("build inner projection: %w", err)
		}
	}
	return &compiledSubquery{
		op:        op,
		arg:       seed,
		outerVars: outerVars,
		scalar:    scalar,
	}, nil
}

// compileUnion compiles the UNION / UNION ALL fold [ir.TranslateSubquery]
// returns for a multi-branch body (rmp #2627).
//
// Every branch is built SEPARATELY, with its own seed [exec.Argument] and its
// own column-index map. The branches cannot share one Argument instance: an
// Argument re-emits its seed row once per Init, so a second leaf reading the
// same instance would see it already consumed. Nor can one column-index map
// serve two branches, for the reason [buildPlanEngine] gives each branch of a
// top-level UNION a scope of its own: a branch's variables are not its
// sibling's.
//
// When combine is set and the body de-duplicates, the branches' ops are folded
// under [exec.NewUnion] exactly as a top-level UNION is (cypher/api.go,
// buildPlanEngine), so a COUNT over a UNION counts DISTINCT rows by the same
// row equality and under the same distinct-row cap as a top-level UNION. In
// every other case the branches are left to be driven one by one.
func (e *subqueryEvaluator) compileUnion(plan ir.LogicalPlan, outerVars []string, scalar []bool, tag uint32, combine bool) (*compiledSubquery, error) {
	var (
		branchPlans []ir.LogicalPlan
		distinct    bool
	)
	// Unfold the left-associative fold back into document order.
	for {
		switch u := plan.(type) {
		case *ir.Union:
			distinct = true
			branchPlans = append(branchPlans, u.Right)
			plan = u.Left
			continue
		case *ir.UnionAll:
			branchPlans = append(branchPlans, u.Right)
			plan = u.Left
			continue
		}
		break
	}
	branchPlans = append(branchPlans, plan)
	for i, j := 0, len(branchPlans)-1; i < j; i, j = i+1, j-1 {
		branchPlans[i], branchPlans[j] = branchPlans[j], branchPlans[i]
	}

	out := &compiledSubquery{outerVars: outerVars, scalar: scalar, branches: make([]*compiledSubquery, 0, len(branchPlans))}
	for _, bp := range branchPlans {
		b, err := e.compileBranch(bp, outerVars, scalar, tag)
		if err != nil {
			return nil, err
		}
		out.branches = append(out.branches, b)
	}
	if combine && distinct {
		op := out.branches[0].op
		for _, b := range out.branches[1:] {
			op = exec.NewUnion(op, b.op, 0).WithByteBudget(resultByteBudget(e.outer.forSubquery()))
		}
		out.op = op
	}
	return out, nil
}

// # Why a drive re-initialises and does not close (rmp #2616)
//
// A compiled pipeline is driven once per OUTER ROW, exactly as the inner side of
// an [exec.CorrelatedApply] or [exec.OptionalApply] is: re-seeded, then
// re-initialised. Init is the reset — every operator's Init starts it over, which
// the Apply family already relies on for every operator an inner side holds — so
// a drive never Closes its pipeline on success.
//
// Closing per row was not a reset, it was a teardown: Close drops each
// operator's reusable buffers (an Expand's output row and its live-adjacency run
// state, a CorrelatedApply's row buffer), and the next Init grew all of them
// again. That churn was most of the inner drive's per-row allocation.
//
// No resource is held open by skipping the Close. The operators whose Close
// releases anything beyond memory — the morsel-parallel leaves, which own worker
// goroutines — are never built inside a subquery: [buildOpts.forSubquery] leaves
// every parallel field at zero, as a safety requirement of its own. Every other
// operator's Close only drops references, and the pipeline becomes garbage with
// the per-execution evaluator. A drive that fails, by an error or a panic,
// still Closes its pipeline, because the statement is abandoned.

// driveOne seeds the inner argument and pulls at most one row, returning
// (true, nil) when one was produced and (false, nil) when the inner plan was
// empty. A short-circuited drive leaves operator state behind, which the next
// drive's Init resets.
func (e *subqueryEvaluator) driveOne(ctx context.Context, cs *compiledSubquery, row expr.RowContext) (bool, error) {
	ended := false
	defer closeUnlessEnded(cs.op, &ended)
	if err := e.prepareDrive(ctx, cs, row); err != nil {
		return false, err
	}
	var dummy exec.Row
	ok, err := cs.op.Next(&dummy)
	if err != nil {
		return false, fmt.Errorf("EXISTS inner drive: %w", err)
	}
	ended = true
	return ok, nil
}

// driveAll drives the inner plan to completion and counts the rows it
// emitted.
func (e *subqueryEvaluator) driveAll(ctx context.Context, cs *compiledSubquery, row expr.RowContext) (int64, error) {
	ended := false
	defer closeUnlessEnded(cs.op, &ended)
	if err := e.prepareDrive(ctx, cs, row); err != nil {
		return 0, err
	}
	var count int64
	for {
		var r exec.Row
		ok, err := cs.op.Next(&r)
		if err != nil {
			return 0, fmt.Errorf("COUNT inner drive: %w", err)
		}
		if !ok {
			break
		}
		count++
	}
	ended = true
	return count, nil
}

// prepareDrive projects the outer RowContext onto the seed Row, re-seeds the
// inner Argument, and re-initialises the inner operator pipeline.
func (e *subqueryEvaluator) prepareDrive(ctx context.Context, cs *compiledSubquery, row expr.RowContext) error {
	n := len(cs.outerVars)
	if cap(cs.seed) < n {
		cs.seed = make(exec.Row, n)
	}
	seedRow := cs.seed[:n]
	for i, v := range cs.outerVars {
		// Downgrade a NodeValue back to IntegerValue(ID) so the inner
		// plan's scan/expand operators see the same NodeID layout they expect.
		bound, _ := row.Get(v)
		seedRow[i] = seedValue(bound, cs.scalar[i])
	}
	if cs.arg != nil {
		cs.arg.SetOuterRow(seedRow)
	}
	// A combined UNION pipeline reads every branch's Argument; each is seeded
	// with the same outer row before the combined Init reaches it.
	for _, b := range cs.branches {
		b.arg.SetOuterRow(seedRow)
	}
	if err := cs.op.Init(ctx); err != nil {
		return fmt.Errorf("subquery init: %w", err)
	}
	return nil
}

// outerVarsFromRow returns the variable names present in row, in
// deterministic order.
//
// It used to filter out a reserved sentinel key, because [expr.EvalWith]
// smuggled its per-evaluation state through the RowContext and every row this
// function saw carried it. That state is now an explicit parameter inside the
// evaluator (#2653), so a RowContext holds nothing but real variable bindings
// and the filter — along with the duplicated copy of the sentinel constant that
// this file had to keep in step with cypher/expr — is gone.
func outerVarsFromRow(row expr.RowContext) []string {
	out := make([]string, 0, row.Len())
	for k := range row.All() {
		out = append(out, k)
	}
	// Sort for deterministic seed-row layout. The compiled schema map mirrors
	// this order via the index assigned in compileSubAST.
	sortStrings(out)
	return out
}

// outerScalars reports, for each of outerVars, whether row binds it to a scalar
// column (rmp #3532, FINDING 5773). A slot of a plan layout answers from the
// plan's own classification ([expr.RowContext.SlotScalar]): there an integer may
// be a node bound by its raw id, so the value cannot tell. Any other binding
// carries a typed value, a node being a node value, so an integer there is a
// number.
func outerScalars(row expr.RowContext, outerVars []string) []bool {
	scalar := make([]bool, len(outerVars))
	for i, v := range outerVars {
		if s, known := row.SlotScalar(v); known {
			scalar[i] = s
			continue
		}
		val, _ := row.Get(v)
		_, scalar[i] = val.(expr.IntegerValue)
	}
	return scalar
}

// downgradeForRow converts a node value, eager or lazy, back to
// the IntegerValue representation expected by inner scans and expands. Other
// values pass through unchanged.
func downgradeForRow(v expr.Value) expr.Value {
	if v == nil {
		return expr.Null
	}
	switch t := v.(type) {
	case expr.NodeValue:
		return expr.IntegerValue(int64(t.ID))
	case *expr.LazyNodeValue:
		// A lazy binding reaches a subquery since rmp #3198. It may be drawn from
		// a pooled arena that is recycled after the row, so only its id may be
		// kept in the seed.
		return expr.IntegerValue(int64(t.ID()))
	default:
		return v
	}
}

// existsToQuery normalises sub to the body the translator takes: the block
// form's own query (a *ast.SingleQuery, or a *ast.MultiQuery for a UNION body),
// or, for the pattern form, a synthetic MATCH so the same translation path
// handles both forms uniformly.
func existsToQuery(sub *ast.ExistsSubquery) ast.Query {
	if sub.Query != nil {
		return sub.Query
	}
	// Where is load-bearing. Without it the inline predicate of a pattern-form
	// EXISTS was DISCARDED on the expression-evaluated path, so
	// `EXISTS { (a)-[:K]->(b) WHERE b.id = 999 }` returned true whenever the bare
	// pattern matched — a predicate that can never hold, answered true. The
	// WHERE-POSITION spelling was unaffected because the planner lowers it to a
	// SemiApply with its own Selection; only this expression path built the inner
	// MATCH by hand and forgot the clause (rmp #2242).
	return &ast.SingleQuery{
		ReadingClauses: []ast.ReadingClause{
			&ast.Match{Pattern: sub.Pattern, Where: sub.Where},
		},
	}
}

// countToQuery is the COUNT counterpart of [existsToQuery], and threads Where
// for the same load-bearing reason (rmp #2242).
func countToQuery(sub *ast.CountSubquery) ast.Query {
	if sub.Query != nil {
		return sub.Query
	}
	return &ast.SingleQuery{
		ReadingClauses: []ast.ReadingClause{
			&ast.Match{Pattern: sub.Pattern, Where: sub.Where},
		},
	}
}

// subqueryRecogniserBody returns the (pattern, where) pair the two
// adjacency-answered recognisers should see for one subquery occurrence,
// whichever of the two spellings the user wrote (rmp #2648).
//
// It is the INVERSE of [existsToQuery] / [countToQuery] above, and
// deliberately lives beside them: those two turn a pattern form into the
// synthetic `MATCH <pattern> [WHERE …]` body the translator compiles, and this
// turns exactly that body back into the pair the recognisers take. Keeping the
// two adjacent is what makes the round trip checkable — see
// TestPatternFormOf_IsInverseOfDesugaring — rather than a claim.
//
// It exists because [ast.CountSubquery] and [ast.ExistsSubquery] carry the same
// question in two shapes, and every fast path takes an [ast.Pattern]. Neo4j has
// no equivalent function because it has no equivalent problem: its parser emits
// one shape (see [ir.PatternFormOf] for the source citations and for the
// boundary this adopts).
//
// A nil pattern is the "not recognisable" answer, which is already what both
// recognisers do with one, so no caller needs a second code path.
//
// It is called from inside the per-occurrence memos in [degreeShapeFor] and
// [labelledHopShapeFor], NOT from the per-row dispatch sites, so the block-form
// walk is paid once per subquery occurrence rather than once per outer row.
func subqueryRecogniserBody(sub ast.Expression) (*ast.Pattern, *ast.Where) {
	var (
		pat   *ast.Pattern
		where *ast.Where
		body  ast.Query
	)
	switch s := sub.(type) {
	case *ast.ExistsSubquery:
		pat, where, body = s.Pattern, s.Where, s.Query
	case *ast.CountSubquery:
		pat, where, body = s.Pattern, s.Where, s.Query
	default:
		return nil, nil
	}
	// The pattern form needs no normalisation: it IS the canonical shape.
	if pat != nil {
		return pat, where
	}
	// A UNION body is never one pattern, so only a one-branch body can be
	// recognised; a *ast.MultiQuery is "not recognisable" (rmp #2627).
	if single, isSingle := body.(*ast.SingleQuery); isSingle {
		if p, w, ok := ir.PatternFormOf(single); ok {
			return p, w
		}
	}
	return nil, nil
}

// sortStrings is a tiny in-place ascending sort used by outerVarsFromRow.
// Stable, single-pass insertion sort is sufficient for the small lists we
// see in practice (typically 1–8 outer vars) and avoids the import of the
// sort package — keeping this file's dependency surface minimal.
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// graph package alias to avoid unused-import error when the type assertions
// inside downgradeForRow are removed by a future refactor.
var _ = graph.NodeID(0)

// Suppress unused-parameter lint for params in the public API surface; the
// expression evaluator passes params to subqueries even when they happen to
// reference none, and the prepareDrive path may grow to forward them when
// parameter-driven subqueries are supported in a future task.
var _ = func(_ map[string]expr.Value) {}
