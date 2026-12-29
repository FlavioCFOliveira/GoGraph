package cypher

// call_subquery_build.go — physical build of the CALL { … } inline subquery
// (rmp #2046). The read builder and the write builder share it; each passes the
// builder it builds children with, so a body that writes is built by the
// write builder and a read-only body by the read builder.

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// callSubqueryChildBuilder builds the child plans of a CALL subquery with the
// read builder, or with the write builder when write is set.
//
// It is a struct with a method, not a func value, for an allocation reason. A
// call through a func value is opaque to escape analysis, so every map handed
// to it leaks — and the schema and Argument maps reach it from
// [buildOperatorRec] and [buildOperatorWriteRec], whose parameters they are.
// When this builder was a closure, that one leak moved the per-execution schema
// and Argument maps of EVERY read to the heap, CALL or not: three objects on a
// cache-hit `MATCH (n:N) RETURN count(n)` (TestReadPathAllocationCeiling). A
// direct call keeps both maps on the stack of [buildPlanEngine].
type callSubqueryChildBuilder struct {
	walker   nodeWalkerIface
	labelSrc labelResolverIface
	reg      expr.FunctionRegistry
	params   map[string]expr.Value
	idxMgr   *index.Manager
	bopts    *buildOpts
	// Read builder only.
	procReg *procs.Registry
	// Write builder only.
	write         bool
	mutator       exec.GraphMutator
	constraintReg *exec.ConstraintRegistry
}

// build builds plan against schema, resolving every Argument leaf through
// argByTag.
func (b *callSubqueryChildBuilder) build(plan ir.LogicalPlan, schema map[string]int, argByTag map[uint32]*exec.Argument) (exec.Operator, error) {
	if b.write {
		return buildOperatorWrite(plan, b.walker, b.labelSrc, b.reg, b.params, schema, b.mutator, b.constraintReg, b.idxMgr, argByTag, b.bopts)
	}
	return buildOperator(plan, b.walker, b.labelSrc, b.reg, b.params, schema, b.idxMgr, b.procReg, argByTag, b.bopts)
}

// buildCallSubquery builds p into an [exec.CallSubquery].
//
// # Row layout
//
// The output row is the outer row followed, for a returning subquery, by the
// returned columns in p.Columns order. Each branch of the body is built against
// the OUTER schema, because its Argument leaf re-emits the whole outer row; the
// branch's importing WITH (or the item-less Projection the translator places
// over the Argument when there is none) is a Projection, which re-lays the row
// and ends the outer scope exactly as a WITH does. A returning branch is then
// projected onto exactly its declared columns, so every branch emits rows of the
// same shape and order, which a de-duplicating UNION compares.
//
// # Scope facts
//
// Each branch is built with columns and scope facts of its own
// ([buildOpts.beginBody]), as for every Apply-family operator whose inner bindings
// are private, so the outer ones are as the outer plan left them. A returned column then needs the one kind of fact that survives a
// projection: whether it holds a scalar, which tells the row binder not to read
// an integer in it as a node id. The entity facts (relationship, path and
// variable-length metadata) are column coordinates below a projection and are
// dropped by every projection, so the returned columns carry none. A UNION may
// combine a scalar in one branch with a node in another. Such a column is recorded
// as scalar, and the branches that put node ids in it are made to return the nodes
// themselves, or a number of the one branch would be read as a node (rmp #3843).
func buildCallSubquery(p *ir.CallSubquery, schema map[string]int, argByTag map[uint32]*exec.Argument, bopts *buildOpts, b *callSubqueryChildBuilder) (exec.Operator, error) {
	if argByTag == nil {
		argByTag = make(map[uint32]*exec.Argument, len(p.ArgTags))
	}
	var outer exec.Operator
	if p.Outer == nil {
		outer = exec.NewSingleRowOperator()
	} else {
		var err error
		if outer, err = b.build(p.Outer, schema, argByTag); err != nil {
			return nil, err
		}
	}
	return buildCallSubqueryBody(p, outer, schema, argByTag, bopts, b)
}

// buildCallSubqueryBody builds the body of p over the already built outer
// operator, whose row layout schema describes, and returns the
// [exec.CallSubquery] that joins them. [buildCallSubquery] calls it after
// building p.Outer; a batch of `CALL { … } IN TRANSACTIONS` calls it with the
// batch's buffered outer rows instead (see [buildInTxBatch]).
func buildCallSubqueryBody(p *ir.CallSubquery, outer exec.Operator, schema map[string]int, argByTag map[uint32]*exec.Argument, bopts *buildOpts, b *callSubqueryChildBuilder) (exec.Operator, error) {
	if argByTag == nil {
		argByTag = make(map[uint32]*exec.Argument, len(p.ArgTags))
	}
	outerWidth := bopts.columns(schema)

	branchPlans, distinct := unfoldCallSubqueryBranches(p.Inner)
	if len(branchPlans) != len(p.ArgTags) {
		return nil, fmt.Errorf("cypher: CALL subquery has %d branches but %d argument tags", len(branchPlans), len(p.ArgTags))
	}
	args := make([]*exec.Argument, len(branchPlans))
	ops := make([]exec.Operator, len(branchPlans))
	scalar := newReturnedScalarFacts(p.Columns)
	for i, bp := range branchPlans {
		body, outerFacts := bopts.beginBody(bp, schema, outerWidth)
		var cols []string
		if pr, ok := bp.(*ir.ProduceResults); ok {
			cols = pr.Columns
			bp = pr.Child
		}
		args[i] = exec.NewArgument()
		argByTag[p.ArgTags[i]] = args[i]
		op, err := b.build(bp, body, argByTag)
		delete(argByTag, p.ArgTags[i])
		if err != nil {
			return nil, err
		}
		if !p.Unit {
			if op, _, err = wrapWithColumnPassthrough(op, cols, body, bopts); err != nil {
				return nil, err
			}
			scalar.note(bopts)
		}
		bopts.endBody(outerFacts)
		ops[i] = op
	}
	if mixed := scalar.mixed(); len(mixed) > 0 {
		for i := range ops {
			ops[i] = scalar.withNodeValues(ops[i], i, mixed, b)
		}
	}
	inner := ops[0]
	for _, op := range ops[1:] {
		if distinct {
			inner = exec.NewUnion(inner, op, 0).WithByteBudget(resultByteBudget(bopts))
		} else {
			inner = exec.NewUnionAll(inner, op)
		}
	}

	if p.Unit {
		bopts.noteWidth(p, schema, outerWidth)
	} else {
		for i, c := range p.Columns {
			schema[c] = outerWidth + i
		}
		scalar.apply(bopts)
		bopts.noteWidth(p, schema, outerWidth+len(p.Columns))
	}
	return exec.NewCallSubquery(outer, inner, args, p.Unit), nil
}

// unfoldCallSubqueryBranches returns the branches of a CALL body in document
// order and whether they are combined by a de-duplicating UNION. A one-branch
// body is returned as itself.
func unfoldCallSubqueryBranches(plan ir.LogicalPlan) ([]ir.LogicalPlan, bool) {
	var (
		rev      []ir.LogicalPlan
		distinct bool
	)
	for {
		switch u := plan.(type) {
		case *ir.Union:
			distinct = true
			rev = append(rev, u.Right)
			plan = u.Left
			continue
		case *ir.UnionAll:
			rev = append(rev, u.Right)
			plan = u.Left
			continue
		}
		break
	}
	rev = append(rev, plan)
	out := make([]ir.LogicalPlan, len(rev))
	for i, bp := range rev {
		out[len(rev)-1-i] = bp
	}
	return out, distinct
}

// returnedScalarFacts holds, for each branch built so far and each returned column,
// in which of the three scalar-column sets the branch recorded the column.
type returnedScalarFacts struct {
	cols     []string
	branches [][]scalarFact
}

// scalarFact is the presence of a column in the three scalar-column sets.
type scalarFact struct{ scalar, alias, aggKey bool }

func (f scalarFact) any() bool { return f.scalar || f.alias || f.aggKey }

func newReturnedScalarFacts(cols []string) *returnedScalarFacts {
	return &returnedScalarFacts{cols: cols}
}

// note records the facts the branch just built left on bopts.
func (f *returnedScalarFacts) note(bopts *buildOpts) {
	facts := make([]scalarFact, len(f.cols))
	if bopts != nil {
		for i, c := range f.cols {
			_, facts[i].scalar = bopts.scalarCols[c]
			_, facts[i].alias = bopts.projAliasScalarCols[c]
			_, facts[i].aggKey = bopts.aggKeyScalarCols[c]
		}
	}
	f.branches = append(f.branches, facts)
}

// mixed returns the columns some branches recorded as scalar and others did not.
func (f *returnedScalarFacts) mixed() []int {
	var out []int
	for i := range f.cols {
		for _, b := range f.branches[1:] {
			if b[i].any() != f.branches[0][i].any() {
				out = append(out, i)
				break
			}
		}
	}
	return out
}

// withNodeValues returns op, the pipeline of a branch, returning node values for the
// node ids of the mixed columns the branch did not record as scalar.
func (f *returnedScalarFacts) withNodeValues(op exec.Operator, branch int, mixed []int, b *callSubqueryChildBuilder) exec.Operator {
	var cols []int
	for _, c := range mixed {
		if !f.branches[branch][c].any() {
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return op
	}
	var g *lpg.ReadView[string, float64]
	if lw, ok := b.walker.(*lpgNodeWalker); ok {
		g = lw.g
	}
	return &nodeValueColumns{Operator: op, cols: cols, g: g}
}

// apply records on bopts, under the returned names, the facts every branch agrees
// on, and a mixed column as scalar.
func (f *returnedScalarFacts) apply(bopts *buildOpts) {
	if bopts == nil {
		return
	}
	for i, c := range f.cols {
		all, some := scalarFact{true, true, true}, false
		for _, b := range f.branches {
			some = some || b[i].any()
			all = scalarFact{all.scalar && b[i].scalar, all.alias && b[i].alias, all.aggKey && b[i].aggKey}
		}
		if all.scalar || some && !all.any() {
			bopts.scalarCols = addFact(bopts.scalarCols, c)
		}
		if all.alias {
			bopts.projAliasScalarCols = addFact(bopts.projAliasScalarCols, c)
		}
		if all.aggKey {
			bopts.aggKeyScalarCols = addFact(bopts.aggKeyScalarCols, c)
		}
	}
}

// nodeValueColumns replaces the node ids in cols of its input's rows by the nodes.
// It is driven by one goroutine.
type nodeValueColumns struct {
	exec.Operator
	cols []int
	g    *lpg.ReadView[string, float64]
	out  exec.Row
}

// Next implements [exec.Operator]. The input's row is copied: it may be a buffer the
// input reuses or a row it still holds.
func (op *nodeValueColumns) Next(out *exec.Row) (bool, error) {
	ok, err := op.Operator.Next(out)
	if err != nil || !ok {
		return false, err
	}
	op.out = append(op.out[:0], *out...)
	for _, c := range op.cols {
		if c < len(op.out) {
			op.out[c] = upgradeNodeIDToValue(op.out[c], op.g)
		}
	}
	*out = op.out
	return true, nil
}

// PlanChildren reports the input.
func (op *nodeValueColumns) PlanChildren() []exec.Operator { return []exec.Operator{op.Operator} }

// addFact adds name to the fact set m, creating it when nil.
func addFact(m map[string]struct{}, name string) map[string]struct{} {
	if m == nil {
		m = make(map[string]struct{})
	}
	m[name] = struct{}{}
	return m
}

// errInTxPath is returned when a `CALL { … } IN TRANSACTIONS` node reaches a
// builder outside the statement driver that owns it ([Engine.runInTransactions]).
// The entry points refuse such statements before any build, so it marks a
// defect rather than a user error.
var errInTxPath = errors.New("cypher: CALL { … } IN TRANSACTIONS can only be built by the autocommit statement driver")

// buildInTxBatch builds one batch of a `CALL { … } IN TRANSACTIONS` statement
// on the write path (rmp #3201): the body of p over the batch's buffered outer
// rows, laid out as the outer query left them. It records the resulting row
// layout and scope facts on bopts.inTx, which the read build of the rest of the
// statement starts from ([buildInTxRows]).
func buildInTxBatch(p *ir.CallSubquery, schema map[string]int, argByTag map[uint32]*exec.Argument, bopts *buildOpts, b *callSubqueryChildBuilder) (exec.Operator, error) {
	st := bopts.inTx
	if st == nil {
		return nil, errInTxPath
	}
	restoreSchema(schema, st.outerSchema)
	bopts.restoreScopeFacts(st.outerFacts)
	op, err := buildCallSubqueryBody(p, exec.NewStaticRows(st.rows), schema, argByTag, bopts, b)
	if err != nil {
		return nil, err
	}
	st.outSchema = copySchema(schema)
	st.outFacts = bopts.snapshotScopeFacts()
	// At least one column, so a batch whose rows carry no variable — a leading
	// CALL with a unit body — still counts its rows when it is materialised.
	st.outCols = positionalColumns(max(schemaWidth(schema), 1))
	return op, nil
}

// buildInTxRows builds the `CALL { … } IN TRANSACTIONS` node of the read build
// that runs after the last batch (rmp #3201): a leaf that emits every row the
// batches produced, with the row layout and scope facts the batch build
// recorded.
func buildInTxRows(schema map[string]int, bopts *buildOpts) (exec.Operator, error) {
	st := bopts.inTx
	if st == nil || st.outSchema == nil {
		return nil, errInTxPath
	}
	restoreSchema(schema, st.outSchema)
	bopts.restoreScopeFacts(st.outFacts)
	rows := st.rows
	if schemaWidth(schema) == 0 {
		// The column that only counted the rows ([buildInTxBatch]) is none of the
		// layout: the next clause would read it for its own first column (rmp #4032).
		rows = make([]exec.Row, len(st.rows))
		for i := range rows {
			rows[i] = exec.Row{}
		}
	}
	return exec.NewStaticRows(rows), nil
}

// positionalColumns returns n placeholder column names, one per row position.
// A batch's rows are read positionally, so the names only size the row.
func positionalColumns(n int) []string {
	cols := make([]string, n)
	for i := range cols {
		cols[i] = "#" + strconv.Itoa(i)
	}
	return cols
}
