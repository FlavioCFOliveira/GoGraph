package cypher

// typed_filter_hint.go — per-row state of the typed filter evaluators: the
// single-key position memo (rmp #3346) and the row-bound Date operand of
// [typedPredRowDate] (rmp #3343).
//
// # The single-key position memo
//
// A typed filter leaf reads one property of the row's node per row. Through
// [lpg.ReadView.NodePropertyScalarByID] that read resolved the key's interned id
// by a string-keyed lookup and binary-searched a wide bag's offset index on
// every row: on portal-base Q027 at eight workers the two were 13 of the 20.6 s
// the filter spent in that read. The read now goes through
// internal/scalarseam's single-key form of the #3342 memo: the id is resolved
// once per read view, and the key is found at the index position it held in
// the previous row's bag, re-verified by one key comparison.
//
// The memo is mutable, so it needs one owner at a time. A typed evaluator may be
// called by several goroutines at once (the parallel scan tier shares a
// predicate), so its state sits behind an atomic pointer that a call takes with
// Swap and gives back with Store: a call that finds it taken reads without the
// memo, which yields the same answer. The state is per evaluator — per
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

// keyHint is the single-key position memo of one typed filter leaf: the key,
// held in an array whose identity binds the [scalarseam.Hint] to it, the hint,
// and the array that backs the hint's one slot, so that the memo costs no
// allocation of its own. Not safe for concurrent use, and never copied once
// [keyHint.init] has run; see [keyHintBox].
type keyHint struct {
	keys [1]string
	hint scalarseam.Hint
	slot [1]scalarseam.HintSlot
}

// init binds the memo to key and backs the hint's slot with k.slot.
func (k *keyHint) init(key string) {
	k.keys[0] = key
	k.hint.Slots = k.slot[:0]
}

// read returns what [lpg.ReadView.NodePropertyScalarByID] returns for the
// memo's key of node id, through the memo.
func (k *keyHint) read(g *lpg.ReadView[string, float64], id graph.NodeID) (lpg.PropertyScalar, bool) {
	return scalarseam.NodeScalar[lpg.PropertyScalar](g, uint64(id), k.keys[:], &k.hint)
}

// keyHintBox lends one [keyHint] to one caller at a time.
//
// # Concurrency
//
// Safe for concurrent use: [keyHintBox.read] takes the memo with an atomic Swap
// and returns it with Store, so at most one goroutine holds it; a concurrent
// caller reads without it.
type keyHintBox struct {
	idle atomic.Pointer[keyHint]
	own  keyHint
}

// newKeyHintBox returns a box whose memo answers key.
func newKeyHintBox(key string) *keyHintBox {
	b := &keyHintBox{}
	b.own.init(key)
	b.idle.Store(&b.own)
	return b
}

// read returns what [lpg.ReadView.NodePropertyScalarByID] returns for the box's
// key of node id: through the memo when no other goroutine holds it, directly
// otherwise.
func (b *keyHintBox) read(g *lpg.ReadView[string, float64], id graph.NodeID) (lpg.PropertyScalar, bool) {
	k := b.idle.Swap(nil)
	if k == nil {
		return g.NodePropertyScalarByID(id, b.own.keys[0])
	}
	sv, ok := k.read(g, id)
	b.idle.Store(k)
	return sv, ok
}

// typedScratch is the per-row state of one [rowTypedPredicate]: one entry per
// leaf that reads a property, indexed by [typedPred.leaf]. One goroutine holds
// it at a time ([rowTypedPredicate.eval]).
type typedScratch struct {
	leaves []typedLeafScratch
}

// typedLeafScratch is the state of one typed leaf: its position memo and, for
// a [typedPredRowDate] leaf, the memo of its operand.
type typedLeafScratch struct {
	kh keyHint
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
