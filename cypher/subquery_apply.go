package cypher

// subquery_apply.go — the projection-position subquery lift (rmp #3197) and the
// body analysis that keeps scalar-use reduction on around a subquery (rmp #3198).
//
// # The lift
//
// A WHERE-position EXISTS { } is planned as a [ir.SemiApply]: the outer pipeline
// drives the inner one per row, with no expression evaluation in between. A
// COUNT { } or EXISTS { } in RETURN / WITH position was instead evaluated per
// outer row by [subqueryEvaluator]: build a [expr.RowContext] for the row,
// dispatch the expression, look the compiled pipeline up in three memo maps,
// project the context back onto a seed row, and drive.
//
// [liftProjectionSubqueries] lowers such an item into a [subqueryApply] beneath
// the projection. The Apply seeds the subquery's compiled inner pipeline straight
// from the outer row, re-initialises it per row without closing it (the #2616
// drive contract), and appends the count or the existence boolean as one column,
// which the projection item then reads.
//
// The lift is physical: the logical plan, and so EXPLAIN, are unchanged. An IR
// lowering would need a new exported Apply-family operator in cypher/ir that
// appends a computed column, which none of the existing ones does.
//
// # Why the answer cannot change
//
// The inner pipeline is the one the evaluator compiles — the same translation
// ([subqueryEvaluator.compileSubASTVars]), the same scoped build options, the
// same correlation set, and the same seed. The correlation set is the names the
// evaluator would have found bound in the first row's context (the bound slots of
// an ungated context: every schema name whose cell is present). The seed of each
// name is [seedValue] of its binding, and the binding is produced by
// [populateRowCtx] under a use that is nodeRefOnly and needsWholeNode for every
// name: a plain node binds its raw id, which downgrades to the same id the eager
// upgrade-then-downgrade yields, and every other kind (relationship, path,
// variable-length list, scalar column) is built exactly as the ungated context
// builds it. Only the dispatch around the drive is removed.
//
// # What is not lifted
//
//   - An occurrence the degree rewrite (rmp #2232) or the labelled-hop count
//     (rmp #2235) recognises for this scope: those answer from the adjacency
//     without any inner plan, which no Apply can beat.
//   - A UNION body, which the evaluator drives branch by branch.
//   - A nested occurrence (`COUNT { … } + 1`), a grouping key (in the
//     aggregation, and in the projection that reads its column), a WHERE predicate
//     and every write build: only a [ir.Projection] item that IS the subquery is
//     lifted, and only on a build that carries a [subqueryEvaluator].

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	lpg "github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// subqueryApplyBuildCount counts the projection-position subqueries lifted into a
// [subqueryApply]. It is a diagnostic seam read only by the in-package tests, to
// assert that the lift fired or declined. Process-global and monotonic, as
// [anchorSwapBuildCount] is; tests snapshot it around a query.
var subqueryApplyBuildCount atomic.Uint64

// liftProjectionSubqueries wraps child with one [subqueryApply] per liftable
// COUNT { } / EXISTS { } item of a projection, and returns the wrapped child with
// the map the projection builder reads the lifted values through: item AST →
// the value's distance from the END of the row the projection receives (1 for
// the outermost Apply). The distance, not an absolute index, is what is recorded
// because each Apply appends exactly one column to whatever row it is given.
//
// It returns child unchanged and a nil map when nothing is liftable.
func liftProjectionSubqueries(
	items []ir.ProjectionItem,
	child exec.Operator,
	schema map[string]int,
	g *lpg.ReadView[string, float64],
	bopts *buildOpts,
) (exec.Operator, map[ast.Expression]int) {
	if bopts == nil {
		return child, nil
	}
	adjacencyDisabled, ok := liftEvaluator(bopts)
	if !ok {
		return child, nil
	}
	var (
		ops   []*subqueryApply
		probe expr.RowContext
		ready bool
		// All the applies of a projection read one layout, and run one after the other.
		bp    *rowBindPlan
		slots *[]expr.Value
	)
	for i := range items {
		sub := items[i].Expr
		var (
			exists bool
			body   ast.Query
		)
		switch s := sub.(type) {
		case *ast.CountSubquery:
			body = countToQuery(s)
		case *ast.ExistsSubquery:
			body, exists = existsToQuery(s), true
		default:
			continue
		}
		if _, union := body.(*ast.MultiQuery); union {
			continue
		}
		pat, where := subqueryRecogniserBody(sub)
		// Both recognisers refuse a nil pattern and an inline WHERE before they
		// look at the context, so the probe is built only when one could accept.
		if !adjacencyDisabled && pat != nil && where == nil {
			if !ready {
				probe, ready = schemaProbeRow(schema), true
			}
			if _, ok := recogniseDegreePattern(pat, where, probe); ok {
				continue
			}
			if _, ok := recogniseLabelledHopPattern(pat, where, probe); ok {
				continue
			}
		}
		// The projection's own input-layout snapshot: the schema is not touched
		// between here and the projection build, and the plan-cache entry memoises
		// it across executions (rmp #3097), keyed on the first item as
		// buildIRProjection keys it.
		if bp == nil {
			rs := bopts.projInputSchema(&items[0], schema).withWalk()
			// One use serves every name: it is never written after this point.
			use := &nodeScalarUse{needsWholeNode: true, nodeRefOnly: true}
			uses := make(map[string]*nodeScalarUse, len(rs.walk))
			for i := range rs.walk {
				uses[rs.walk[i].name] = use
			}
			bp, slots = newRowBindPlan(rs, bopts, g, uses), new([]expr.Value)
		}
		op := &subqueryApply{
			outer:   child,
			subEval: bopts.subEval,
			sub:     sub,
			body:    body,
			exists:  exists,
			bp:      bp,
			slots:   slots,
		}
		child = op
		ops = append(ops, op)
		subqueryApplyBuildCount.Add(1)
	}
	if len(ops) == 0 {
		return child, nil
	}
	lifted := make(map[ast.Expression]int, len(ops))
	for i, op := range ops {
		lifted[op.sub] = len(ops) - i
		op.above, op.appends = len(ops)-1-i, i > 0
	}
	return child, lifted
}

// liftEvaluator reports whether the build carries a subquery evaluator a
// [subqueryApply] can drive, and whether the adjacency-answered rewrites are
// disabled for it. It allocates nothing, because every projection build of a read
// calls it, lifted or not.
func liftEvaluator(bopts *buildOpts) (adjacencyDisabled, ok bool) {
	switch s := bopts.subEval.(type) {
	case *subqueryEvaluator:
		if s == nil {
			return false, false
		}
		return s.adjacencyCountsDisabled, true
	case *scaffoldSubEval:
		if s == nil {
			return false, false
		}
		eng := (*readBuildScaffold)(s).labelSrc.eng
		return eng != nil && !eng.adjacencyCountRewritesEnabled, true
	}
	return false, false
}

// resolveSubqueryEvaluator returns the real evaluator behind a build's
// [expr.SubqueryEvaluator], which [liftEvaluator] has already accepted.
//
// It is called on the first outer row, not at build, because a read build
// carries a [scaffoldSubEval] whose real evaluator is created on first use and
// bound to the execution's parameters, which are bound only after the build
// ([readBuildScaffold.bind]). Resolving it at build would bind an evaluator
// without them, and a hoisted literal in the body would then read as unbound
// (rmp #2507).
func resolveSubqueryEvaluator(se expr.SubqueryEvaluator) *subqueryEvaluator {
	switch s := se.(type) {
	case *subqueryEvaluator:
		return s
	case *scaffoldSubEval:
		return &(*readBuildScaffold)(s).evaluators().subEval
	}
	return nil
}

// schemaProbeRow returns a context binding every name of schema to NULL. The
// adjacency recognisers read a context only to ask which names are bound, which
// at plan time is exactly the schema.
func schemaProbeRow(schema map[string]int) expr.RowContext {
	m := make(map[string]expr.Value, len(schema))
	for name := range schema {
		m[name] = expr.Null
	}
	return expr.RowContextOf(m)
}

// liftedSubqueryRead returns the projection evaluator of a lifted item whose
// value sits back columns from the end of the row.
func liftedSubqueryRead(back int) func(exec.Row) (expr.Value, error) {
	return func(row exec.Row) (expr.Value, error) {
		if i := len(row) - back; i >= 0 && row[i] != nil {
			return row[i], nil
		}
		return expr.Null, nil
	}
}

// subqueryApply drives a COUNT { } or EXISTS { } subquery once per outer row and
// emits the outer row with the subquery's value appended (rmp #3197). See the
// file comment for why its answer equals the expression evaluator's.
//
// It is NOT safe for concurrent use: like every operator, one pipeline instance
// is driven by one goroutine.
type subqueryApply struct {
	outer exec.Operator
	// subEval is the build's subquery evaluator, resolved on the first row by
	// [resolveSubqueryEvaluator].
	subEval expr.SubqueryEvaluator
	sub     ast.Expression
	body    ast.Query
	exists  bool
	bp      *rowBindPlan

	ctx context.Context //nolint:containedctx // stored for the per-Next drive

	// cs is the compiled inner pipeline, built on the first outer row, as the
	// evaluator builds it, because the correlation set is the first row's
	// bound names.
	cs *compiledSubquery
	// slotOf[i] is the binding slot that seeds cs.outerVars[i].
	slotOf []int
	// slots is the buffer of the bound row, shared by the applies of one projection: each
	// has read its input before it fills it.
	slots *[]expr.Value

	pull exec.Row
	// out is the row this apply made room for. The applies above it, of which there are
	// above, append their values to that row: appends reports that outer is such an apply.
	out     exec.Row
	above   int
	appends bool
}

// Init implements [exec.Operator].
func (op *subqueryApply) Init(ctx context.Context) error {
	op.ctx = ctx
	return op.outer.Init(ctx)
}

// Next implements [exec.Operator].
func (op *subqueryApply) Next(out *exec.Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	op.pull = nil
	ok, err := op.outer.Next(&op.pull)
	if err != nil || !ok {
		return false, err
	}
	row := op.pull

	width := op.bp.rs.width
	if cap(*op.slots) < width {
		*op.slots = make([]expr.Value, width)
	}
	slots := (*op.slots)[:width]
	clear(slots)
	populateRowCtx(slots, row, op.bp, nil)

	if op.cs == nil {
		if err := op.compile(slots); err != nil {
			return false, err
		}
	}
	cs := op.cs
	n := len(cs.outerVars)
	if cap(cs.seed) < n {
		cs.seed = make(exec.Row, n)
	}
	seed := cs.seed[:n]
	for i, s := range op.slotOf {
		seed[i] = seedValue(slots[s], cs.scalar[i])
	}
	cs.arg.SetOuterRow(seed)
	if err := cs.op.Init(op.ctx); err != nil {
		return false, fmt.Errorf("subquery init: %w", err)
	}
	v, err := op.drive(cs)
	if err != nil {
		return false, err
	}

	need := len(row) + 1
	if op.appends && cap(row) >= need {
		row = append(row, v) // the room the lowest apply made
		*out = row
		return true, nil
	}
	if cap(op.out) < need+op.above {
		op.out = make(exec.Row, need+op.above)
	}
	op.out = op.out[:need]
	copy(op.out, row)
	op.out[len(row)] = v
	*out = op.out
	return true, nil
}

// compile builds the inner pipeline against the names bound in the first row,
// in the sorted order [outerVarsFromRow] gives the evaluator.
func (op *subqueryApply) compile(slots []expr.Value) error {
	walk := op.bp.rs.walk
	// Only what the body names is passed into it, unless it can read a variable without
	// naming it: n items over m variables otherwise make n pipelines m columns wide.
	named := map[string]struct{}{}
	all := !analyseSubqueryBodyUse(op.sub, map[string]bool{}, func(name string) *nodeScalarUse {
		named[name] = struct{}{}
		return &nodeScalarUse{}
	})
	var names []string
	columns := make(map[string]int, len(named))
	for i := range walk {
		if _, ok := named[walk[i].name]; (ok || all) && i < len(slots) && slots[i] != nil {
			if _, twice := columns[walk[i].name]; !twice {
				columns[walk[i].name] = i
			}
			names = append(names, walk[i].name)
		}
	}
	slices.Sort(names)
	kind := "COUNT"
	if op.exists {
		kind = "EXISTS"
	}
	// The binding program classifies every slot: a scalar column passes through
	// populateRowCtx unchanged, and the inner build must keep it a scalar too
	// (rmp #3532, FINDING 5773). Every other plain variable here is a node bound
	// by its raw id (nodeRefOnly), which no value test could tell from a number.
	vars := op.bp.resolved()
	slotOf := make([]int, len(names))
	scalar := make([]bool, len(names))
	for i, name := range names {
		j := columns[name]
		slotOf[i] = j
		scalar[i] = j < len(vars) && vars[j].kind&bindScalarPassThrough != 0
	}
	cs, err := resolveSubqueryEvaluator(op.subEval).compileSubASTVars(op.body, names, scalar, !op.exists)
	if err != nil {
		return fmt.Errorf("compile %s subquery: %w", kind, err)
	}
	if cs.op == nil || cs.arg == nil || cs.branches != nil {
		// Unreachable: a UNION body is never lifted.
		return fmt.Errorf("compile %s subquery: lifted body is not a single pipeline", kind)
	}
	op.slotOf = slotOf
	op.cs = cs
	return nil
}

// drive pulls the seeded pipeline: one row for EXISTS, every row for COUNT. A
// successful drive leaves the pipeline open for the next Init, as the
// evaluator's drives do; a failed one closes it.
func (op *subqueryApply) drive(cs *compiledSubquery) (expr.Value, error) {
	if op.exists {
		op.pull = nil
		ok, err := cs.op.Next(&op.pull)
		if err != nil {
			_ = cs.op.Close() // the drive's own error is the one reported
			return nil, fmt.Errorf("EXISTS inner drive: %w", err)
		}
		return expr.BoolValue(ok), nil
	}
	var count int64
	for {
		op.pull = nil
		ok, err := cs.op.Next(&op.pull)
		if err != nil {
			_ = cs.op.Close() // the drive's own error is the one reported
			return nil, fmt.Errorf("COUNT inner drive: %w", err)
		}
		if !ok {
			return expr.IntegerValue(count), nil
		}
		count++
	}
}

// Close implements [exec.Operator].
func (op *subqueryApply) Close() error {
	err := op.outer.Close()
	if op.cs != nil {
		if cerr := op.cs.op.Close(); err == nil {
			err = cerr
		}
	}
	op.out, *op.slots = nil, nil
	return err
}

// analyseSubqueryBodyUse records, for [analyseNodeScalarUse], how the body of the
// subquery sub uses each name it mentions (rmp #3198). It returns false when the
// body can reach an outer variable without spelling its name, in which case the
// caller must bail to the eager path.
//
// Every name the body mentions gets a use, so a gated context never omits a
// variable the subquery correlates on: the walk over-approximates, since a name
// the body binds afresh is indistinguishable here from an outer one.
//
// The classification follows what the subquery's seed row carries: the id of a
// correlated node, and a correlated relationship itself ([seedValue]):
//
//   - IDENTITY — a pattern element or path variable, the receiver of a property
//     access or label test, a relationship pattern with a property map, or a name
//     the body binds (alias, UNWIND, FOREACH,
//     comprehension or reduce variable). The name goes into identity, marked
//     true when a body expression reads it (a receiver); the caller makes it
//     nodeRefOnly when nothing else in the expression needs it, and loads it in
//     full when the outer expression needs it too and a body expression reads
//     it (rmp #3202).
//   - ENTITY — any other occurrence of a bare variable, such as `RETURN n`,
//     `m = n` or a function argument. It sets needsWholeNode, so the node is
//     fully loaded.
//
// It bails on `RETURN *` / `WITH *`, which project every variable in scope
// without naming one, and on a procedure CALL, whose YIELD binds names the
// walk does not see.
func analyseSubqueryBodyUse(sub ast.Expression, identity map[string]bool, get func(string) *nodeScalarUse) bool {
	ident := func(name string) {
		get(name)
		if _, seen := identity[name]; !seen {
			identity[name] = false
		}
	}
	identPtr := func(name *string) {
		if name != nil {
			ident(*name)
		}
	}
	projection := func(p *ast.Projection) bool {
		if p == nil {
			return true
		}
		if p.All {
			return false
		}
		for _, it := range p.Items {
			if it != nil {
				identPtr(it.Alias)
			}
		}
		return true
	}
	// receivers holds the variables met as the receiver of a property access or
	// a label test. ast.Walk is pre-order, so the parent is always seen first.
	var receivers map[*ast.Variable]struct{}
	receiver := func(x ast.Expression) {
		if v, ok := x.(*ast.Variable); ok {
			if receivers == nil {
				receivers = map[*ast.Variable]struct{}{}
			}
			receivers[v] = struct{}{}
		}
	}
	for n := range ast.Walk(sub) {
		switch x := n.(type) {
		case *ast.Call:
			return false
		case *ast.Return:
			if !projection(x.Projection) {
				return false
			}
		case *ast.With:
			if !projection(x.Projection) {
				return false
			}
		case *ast.NodePattern:
			identPtr(x.Variable)
		case *ast.RelationshipPattern:
			identPtr(x.Variable)
			if x.Variable != nil && x.Properties != nil {
				// The map reads the properties of the relationship, which the seed
				// row carries as a value (rmp #3930).
				identity[*x.Variable] = true
			}
		case *ast.PathPattern:
			identPtr(x.Variable)
		case *ast.PatternComprehension:
			identPtr(x.Variable)
		case *ast.ListComprehension:
			ident(x.Variable)
		case *ast.ReduceExpr:
			ident(x.AccVar)
			ident(x.ElemVar)
		case *ast.Unwind:
			ident(x.Variable)
		case *ast.Foreach:
			ident(x.Var)
		case *ast.Property:
			receiver(x.Receiver)
		case *ast.LabelPredicate:
			receiver(x.Receiver)
		case *ast.Variable:
			if _, ok := receivers[x]; ok {
				get(x.Name)
				identity[x.Name] = true
			} else {
				get(x.Name).needsWholeNode = true
			}
		}
	}
	return true
}
