package cypher

// typed_filter_hint.go — per-row state of the typed filter evaluators: the
// per-row node property reads (rmp #3346, #3351) and the row-bound Date operand
// of [typedPredRowDate] (rmp #3343).
//
// # One bag resolution per node per row
//
// A typed filter reads properties of the row's nodes. Each read of
// [lpg.ReadView.NodePropertyScalarByID] takes the node's property-shard read
// lock and looks the node's bag up in the shard map; on portal-base Q076 those
// two and the bag's first touch were 45 % of the query's CPU, and Q076's
// filter `other.signingDate >= firstSeen AND other.signingDate < …` read the
// same property twice per row, once per conjunct (rmp #3351). Q027's
// `c.price >= … AND c.price < … AND c.year = …` read the bag three times.
//
// [propRowReads] groups the evaluator's property-reading leaves by receiver
// node (its row or chunk column) and reads each group's distinct keys in ONE
// call on the group's first read in a row: one lock, one map lookup, one bag
// touch, every key decoded under it; the other leaves of the group take their
// key's answer from the group. The call goes through internal/scalarseam's
// memoised reads (rmp #3342, #3346): each key's interned id is resolved once per
// read view, and a wide bag is read at the index positions the previous row's
// bag held, re-verified by one key comparison.
//
// Reusing an answer within one row evaluation is result-identical: the
// evaluation has no side effect, so no write of the statement can fall between
// two reads of it; at a snapshot (a non-nil [lpg.Snapshot]) a second read
// would return the same value whatever commits meanwhile, because the undo
// chain restores the pre-image for it; on the current-state view (nil
// snapshot) a second read could observe a commit that landed between the two,
// and a row evaluated with the state now sees one value of the node, read at
// one instant inside its evaluation, for every conjunct — the answer an
// isolated reader gets (a concurrent caller without the state reads each leaf,
// as before). A row whose group was read for another row is read again:
// answers are never kept across rows.
//
// The state is mutable, so it needs one owner at a time. A typed evaluator may
// be called by several goroutines at once (the parallel scan tier shares a
// predicate), so its state sits behind an atomic pointer that a call takes with
// Swap and gives back with Store: a call that finds it taken reads each leaf
// directly, which yields the same answer. The state is per evaluator — per
// execution — and bounded by its keys; nothing is shared between executions.
//
// # The row-bound Date operand
//
// Q076's third filter, `other.signingDate >= firstSeen AND other.signingDate <
// firstSeen + duration({months: 12})`, compares a node's Date property with a
// value computed from an outer-row column, 23.9 M times for 41 k outer rows.
// The boxed evaluator built a RowContext per row, resolved every variable by
// name ([expr.RowLayout.Index]) and re-evaluated the bound. The typed evaluator
// reads the column cell directly — its slot was resolved when the plan was —
// and computes the operand once per distinct cell value: the operand grammar
// ([parseRowDateOperand]) admits only a scalar-column variable, alone or
// shifted by a duration() of constant arguments, which is a pure function of
// that cell, so reusing it while the cell repeats is indistinguishable from
// recomputing it. Under a correlated apply the cell repeats for every inner row
// of one outer row, so the bound is computed once per outer row.

import (
	"strings"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// readGroupSpec is one receiver node's share of a typed predicate's property
// reads, as [typedPred.bindReads] collects them: the receiver's column and its
// distinct keys, in first-read order.
type readGroupSpec struct {
	col  int
	keys []string
}

// propRowReads is the per-row property read state of one typed evaluator: one
// [propReadGroup] per receiver node, indexed by [typedPred.rgrp]. It is not
// safe for concurrent use; its evaluator lends it to one caller at a time.
type propRowReads struct {
	// row numbers the evaluations: [propRowReads.nextRow] advances it, and a
	// group read under an older number is stale.
	row    uint64
	groups []propReadGroup
}

// propReadGroup is the read state of one receiver node: its distinct keys,
// whose slice identity binds hint to them, the memo, and the answers of the
// last read, made for node id in evaluation row.
type propReadGroup struct {
	keys    []string
	hint    scalarseam.Hint
	out     []lpg.PropertyScalar
	present []bool
	row     uint64
	id      graph.NodeID
}

// newPropRowReads returns the read state of specs, with every buffer sized
// once: no read allocates afterwards.
func newPropRowReads(specs []readGroupSpec) *propRowReads {
	n := 0
	for _, s := range specs {
		n += len(s.keys)
	}
	var (
		out     = make([]lpg.PropertyScalar, n)
		present = make([]bool, n)
		slots   = make([]scalarseam.HintSlot, n)
	)
	r := &propRowReads{groups: make([]propReadGroup, len(specs))}
	at := 0
	for i, s := range specs {
		k := len(s.keys)
		r.groups[i] = propReadGroup{
			keys:    s.keys,
			out:     out[at : at+k : at+k],
			present: present[at : at+k : at+k],
		}
		r.groups[i].hint.Slots = slots[at : at : at+k]
		at += k
	}
	return r
}

// nextRow starts a new row evaluation: every group is read again on its first
// use.
func (r *propRowReads) nextRow() { r.row++ }

// read returns what [lpg.ReadView.NodePropertyScalarByID] returns for key ki of
// group gi on node id. The group's keys are read in one call on the group's
// first read in the current row; the later reads of the row take its answers.
func (r *propRowReads) read(g *lpg.ReadView[string, float64], gi, ki int, id graph.NodeID) (lpg.PropertyScalar, bool) {
	gr := &r.groups[gi]
	if gr.row != r.row || gr.id != id {
		if len(gr.keys) == 1 {
			gr.out[0], gr.present[0] = scalarseam.NodeScalar[lpg.PropertyScalar](g, uint64(id), gr.keys, &gr.hint)
		} else {
			scalarseam.NodeScalars(g, uint64(id), gr.keys, &gr.hint, gr.out, gr.present)
		}
		gr.row, gr.id = r.row, id
	}
	return gr.out[ki], gr.present[ki]
}

// resolves returns the bag resolutions the groups' reads ran.
func (r *propRowReads) resolves() int {
	n := 0
	for i := range r.groups {
		n += r.groups[i].hint.Resolves
	}
	return n
}

// propRowReadsBox lends one [propRowReads] to one caller at a time.
//
// # Concurrency
//
// Safe for concurrent use: [propRowReadsBox.take] hands the state out with an
// atomic Swap and [propRowReadsBox.give] returns it with Store, so at most one
// goroutine holds it; a concurrent caller gets nil and reads directly.
type propRowReadsBox struct {
	idle atomic.Pointer[propRowReads]
	own  *propRowReads
}

// newPropRowReadsBox returns a box holding the read state of specs.
func newPropRowReadsBox(specs []readGroupSpec) *propRowReadsBox {
	b := &propRowReadsBox{own: newPropRowReads(specs)}
	b.idle.Store(b.own)
	return b
}

// take returns the read state, started on a new row, or nil when another
// goroutine holds it.
func (b *propRowReadsBox) take() *propRowReads {
	r := b.idle.Swap(nil)
	if r != nil {
		r.nextRow()
	}
	return r
}

// give returns r, taken by [propRowReadsBox.take], to the box; nil is a no-op.
func (b *propRowReadsBox) give(r *propRowReads) {
	if r != nil {
		b.idle.Store(r)
	}
}

// typedScratch is the per-row state of one [rowTypedPredicate]: the property
// reads, and one entry per leaf that reads a property, indexed by
// [typedPred.leaf]. One goroutine holds it at a time ([rowTypedPredicate.eval]).
type typedScratch struct {
	reads  *propRowReads
	leaves []typedLeafScratch
}

// typedLeafScratch is the state of one typed leaf: for a [typedPredRowDate]
// leaf, the memo of its operand.
type typedLeafScratch struct {
	// memoSet reports that memoIn, memoDays and memoOK hold the operand
	// computed for the cell value memoIn.
	memoSet  bool
	memoOK   bool
	memoIn   expr.DateValue
	memoDays int64
}

// rowDateOperand is the parsed operand of a [typedPredRowDate] leaf: the scalar
// column variable it reads and, when it is shifted, the whole `var ± duration(…)`
// expression.
type rowDateOperand struct {
	name  string
	col   int
	shift ast.Expression
}

// parseRowDateOperand reports whether e is an operand the typed row evaluator
// can compute from the row alone: a variable bound to a scalar column, or such
// a variable plus or minus a duration() call whose arguments are constants of
// the statement. Both are pure functions of the variable's cell, which is what
// licenses memoising them on that cell.
//
// The variable must be a scalar column ([isScalarColumn]): its cell holds a
// value materialised at query time, which the boxed path binds unchanged.
// duration() is pure in its arguments (its map form reads no clock: cypher/funcs
// durationFromMap) and is the built-in only when reg resolves the openCypher
// built-ins, which FoldsStatementConstants reports — a user registry may bind
// the name to a function of unknown determinism.
func parseRowDateOperand(e ast.Expression, schema map[string]int, bopts *buildOpts, reg expr.FunctionRegistry) (rowDateOperand, bool) {
	var (
		v     *ast.Variable
		shift ast.Expression
	)
	switch x := e.(type) {
	case *ast.Variable:
		v = x
	case *ast.BinaryOp:
		if x.Operator != "+" && x.Operator != "-" {
			return rowDateOperand{}, false
		}
		lv, isVar := x.Left.(*ast.Variable)
		fi, isCall := x.Right.(*ast.FunctionInvocation)
		if !isVar || !isCall || !isConstantDurationCall(fi) || !foldsBuiltins(reg) {
			return rowDateOperand{}, false
		}
		v, shift = lv, x
	default:
		return rowDateOperand{}, false
	}
	col, inSchema := schema[v.Name]
	if !inSchema || !isScalarColumn(v.Name, bopts) {
		return rowDateOperand{}, false
	}
	return rowDateOperand{name: v.Name, col: col, shift: shift}, true
}

// isConstantDurationCall reports whether fi is the built-in duration() over one
// argument that is a literal, a parameter, or a map literal of literals and
// parameters: a value fixed for the statement.
func isConstantDurationCall(fi *ast.FunctionInvocation) bool {
	if len(fi.Namespace) != 0 || fi.Distinct || fi.CountStar || len(fi.Args) != 1 || !strings.EqualFold(fi.Name, "duration") {
		return false
	}
	if ml, isMap := fi.Args[0].(*ast.MapLiteral); isMap {
		for _, mv := range ml.Values {
			if !isConstantScalarArg(mv) {
				return false
			}
		}
		return true
	}
	return isConstantScalarArg(fi.Args[0])
}

// isConstantScalarArg reports whether a is a scalar literal or a parameter.
func isConstantScalarArg(a ast.Expression) bool {
	switch a.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		return true
	}
	return false
}

// foldsBuiltins reports whether reg resolves the openCypher built-ins, as the
// engine's per-statement registry reports through FoldsStatementConstants.
func foldsBuiltins(reg expr.FunctionRegistry) bool {
	f, ok := reg.(interface{ FoldsStatementConstants() bool })
	return ok && f.FoldsStatementConstants()
}

// dateEpochDays returns the day count since 1970-01-01 of d, the count a stored
// Date carries ([temporalprop.FromExpr] stores ToTime().Unix()/86400), and true;
// false when d is not a real calendar day, whose generic (year, month, day)
// order the day count would not reproduce.
func dateEpochDays(d expr.DateValue) (int64, bool) {
	if d.Month < 1 || d.Month > 12 || d.Day < 1 {
		return 0, false
	}
	maxDay := [13]int{0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[d.Month]
	if d.Month == 2 && d.Year%4 == 0 && (d.Year%100 != 0 || d.Year%400 == 0) {
		maxDay = 29
	}
	if d.Day > maxDay {
		return 0, false
	}
	return d.ToTime().Unix() / 86400, true
}

// rowDateOperandDays returns the day count of tp's operand for row, computing
// it at most once per distinct cell value while the scratch is held, and
// reports false when the typed path cannot decide the row with it: the operand
// variable is not bound as the boxed path binds it, its cell is not a Date, or
// the operand is not a calendar Date or raised an error (the boxed path then
// raises it).
func (tp *typedPred) rowDateOperandDays(row exec.Row, vars []boundVar, rp *rowTypedPredicate, sc *typedScratch) (int64, bool) {
	b := &vars[tp.opWalkIdx]
	// The binding the boxed path gives the variable: an entity kind may be
	// rebuilt from other columns, and a gated plan leaves a variable it does not
	// name unbound unless it is a scalar pass-through column.
	if b.kind&bindEntityKinds != 0 || (rp.bp.gated && b.kind&(bindScalarPassThrough|bindScalarUsed) == 0) {
		return 0, false
	}
	if b.col >= len(row) {
		return 0, false
	}
	d, isDate := row[b.col].(expr.DateValue)
	if !isDate {
		return 0, false
	}
	var ls *typedLeafScratch
	if sc != nil {
		ls = &sc.leaves[tp.leaf]
		if ls.memoSet && ls.memoIn == d {
			return ls.memoDays, ls.memoOK
		}
	}
	days, ok := dateEpochDays(d)
	if ok && tp.shift != nil {
		rp.boundEvals.Add(1)
		v, err := evalRowExpr(rp.bp.bopts, tp.shift, expr.NewRowContext(tp.opLayout, []expr.Value{d}), rp.params, rp.reg)
		rd, isRD := v.(expr.DateValue)
		ok = err == nil && isRD
		if ok {
			days, ok = dateEpochDays(rd)
		}
	}
	if ls != nil {
		ls.memoSet, ls.memoIn, ls.memoDays, ls.memoOK = true, d, days, ok
	}
	return days, ok
}

// newRowDatePred returns the [typedPredRowDate] leaf `varName.prop op od` for
// the node variable varName at column col.
func newRowDatePred(varName string, col int, op, prop string, od rowDateOperand) typedPred {
	tp := typedPred{
		kind: typedPredRowDate, varName: varName, col: col, op: op, prop: prop,
		opVar: od.name, opCol: od.col, shift: od.shift,
	}
	if od.shift != nil {
		// The shift is evaluated against the operand variable alone.
		tp.opLayout = expr.NewRowLayout([]string{od.name})
	}
	return tp
}
