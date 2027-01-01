package cypher

// typed_filter_hint.go — the row-bound Date operand of [typedPredRowDate] in the typed
// filter of a row (rmp #3343). The properties themselves are read through the kept nodes of
// the build ([nodeReads]), so the leaves of a filter share one read of each node of the row.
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
//
// Q055's burst bound, `c2.signingDate <= c1.signingDate + duration({days:
// 30})`, reads its operand from a NODE property instead (rmp #3352). The
// grammar admits `v.prop`, alone or shifted by the same constant duration(),
// for a bound node variable v: the property is read per row, and the shift is
// memoised on the stored day count it reads, so a run of rows over
// one outer node computes it once. The memo is keyed on the value read, not on
// the node, so a property written between two rows of one statement is never
// answered from a stale entry. An unshifted `v.prop` operand makes the leaf a
// [typedPredPropCmp], which compares the two properties for every scalar kind
// the typed grammar decides, Dates included.

import (
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// typedScratch is the state that one [rowTypedPredicate] keeps between rows: one entry per
// leaf that keeps something, indexed by [typedPred.leaf], and the relationship that the leaves read
// of the row (typed_rels.go). One goroutine holds it at a time ([rowTypedPredicate.eval]).
type typedScratch struct {
	leaves []typedLeafScratch
	rel    scratchRel
}

// typedLeafScratch is the state of one typed leaf: for a [typedPredRowDate]
// leaf, the memo of its operand; for a property of a relationship, its token, 0 until it is known.
type typedLeafScratch struct {
	token uint32
	// memoSet reports that memoDays and memoOK hold the operand computed for
	// the cell value memoIn (a scalar-column operand) or for the stored day
	// count memoKey (a node-property operand; rmp #3352).
	memoSet  bool
	memoOK   bool
	memoIn   expr.DateValue
	memoKey  int64
	memoDays int64
}

// rowDateOperand is the parsed operand of a [typedPredRowDate] or
// [typedPredPropCmp] leaf: the variable it reads, the property it reads of
// that variable (empty for a scalar-column operand) and, when it is shifted,
// the `x ± duration(…)` expression evaluated with x bound to the variable's
// cell or, for a property operand, to the property's Date.
type rowDateOperand struct {
	name  string
	prop  string
	col   int
	shift ast.Expression
}

// parseRowDateOperand reports whether e is an operand the typed row evaluator
// can compute from the row alone: a variable bound to a scalar column, a
// property of a bound node variable (rmp #3352), or either of those plus or
// minus a duration() call whose arguments are constants of the statement. Each
// is a pure function of the value it reads — the variable's cell, or the
// property's stored value — which is what licenses memoising it on that value.
//
// The scalar-column variable must be one ([isScalarColumn]): its cell holds a
// value materialised at query time, which the boxed path binds unchanged. The
// node property is accepted on exactly the receiver rule of a typed leaf
// ([nodePropAtAnyCol]), and read per row as the leaf's own property is.
// duration() is pure in its arguments (its map form reads no clock: cypher/funcs
// durationFromMap) and is the built-in only when reg resolves the openCypher
// built-ins, which FoldsStatementConstants reports — a user registry may bind
// the name to a function of unknown determinism.
func parseRowDateOperand(e ast.Expression, schema map[string]int, bopts *buildOpts, reg expr.FunctionRegistry) (rowDateOperand, bool) {
	base := e
	var shift *ast.BinaryOp
	if x, isBO := e.(*ast.BinaryOp); isBO {
		if x.Operator != "+" && x.Operator != "-" {
			return rowDateOperand{}, false
		}
		fi, isCall := x.Right.(*ast.FunctionInvocation)
		if !isCall || !isConstantDurationCall(fi) || !foldsBuiltins(reg) {
			return rowDateOperand{}, false
		}
		base, shift = x.Left, x
	}
	switch v := base.(type) {
	case *ast.Variable:
		col, inSchema := schema[v.Name]
		if !inSchema || !isScalarColumn(v.Name, bopts) {
			return rowDateOperand{}, false
		}
		od := rowDateOperand{name: v.Name, col: col}
		if shift != nil {
			od.shift = shift
		}
		return od, true
	case *ast.Property:
		recv, isVar := v.Receiver.(*ast.Variable)
		if !isVar {
			return rowDateOperand{}, false
		}
		prop, col, ok := nodePropAtAnyCol(v, schema, bopts)
		if !ok {
			return rowDateOperand{}, false
		}
		od := rowDateOperand{name: recv.Name, prop: prop, col: col}
		if shift != nil {
			// The shift is evaluated with the receiver's name bound to the
			// property's Date: the value the boxed path adds the duration to.
			od.shift = &ast.BinaryOp{Left: &ast.Variable{Name: recv.Name}, Right: shift.Right, Operator: shift.Operator}
		}
		return od, true
	}
	return rowDateOperand{}, false
}

// isConstantDurationCall reports whether fi is the built-in duration() over one
// argument that is a literal, a parameter, or a map literal of literals and
// parameters: a value fixed for the statement.
func isConstantDurationCall(fi *ast.FunctionInvocation) bool {
	if fi.Distinct || fi.CountStar || len(fi.Args) != 1 || fi.Builtin() != "duration" {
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
func (tp *typedPred) rowDateOperandDays(c *rowEval) (int64, bool) {
	if tp.opProp != "" {
		return tp.nodePropOperandDays(c)
	}
	b, rp := &c.vars[tp.opWalkIdx], c.rp
	// The binding the boxed path gives the variable: an entity kind may be
	// rebuilt from other columns, and a gated plan leaves a variable it does not
	// name unbound unless it is a scalar pass-through column.
	if b.kind&bindEntityKinds != 0 || (rp.bp.gated && b.kind&(bindScalarPassThrough|bindScalarUsed) == 0) {
		return 0, false
	}
	if b.col >= len(c.row) {
		return 0, false
	}
	d, isDate := c.row[b.col].(expr.DateValue)
	if !isDate {
		return 0, false
	}
	var ls *typedLeafScratch
	if c.sc != nil {
		ls = &c.sc.leaves[tp.leaf]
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

// nodePropOperandDays is [typedPred.rowDateOperandDays] for a node-property
// operand (rmp #3352). The operand node must be bound as the boxed path binds a
// plain node ([rowEval.nodeID]); its property is read through the kept nodes
// ([rowEval.property]) and must hold a Date. An absent or non-Date property, like a shift that
// raises or leaves the calendar, leaves the row undecided: the boxed path then
// answers it, raising what it raises. The shift is computed at most once per
// distinct stored day count while the scratch is held.
func (tp *typedPred) nodePropOperandDays(c *rowEval) (int64, bool) {
	rp := c.rp
	id, ok := c.nodeID(&c.vars[tp.opWalkIdx])
	if !ok {
		return 0, false
	}
	pv, present := c.property(id, tp.opProp)
	if !present {
		return 0, false
	}
	stored, isDate := scalarseam.DateDays(pv)
	if !isDate {
		return 0, false
	}
	if tp.shift == nil {
		return stored, true
	}
	var ls *typedLeafScratch
	if c.sc != nil {
		ls = &c.sc.leaves[tp.leaf]
	}
	if ls != nil && ls.memoSet && ls.memoKey == stored {
		return ls.memoDays, ls.memoOK
	}
	rp.boundEvals.Add(1)
	v, err := evalRowExpr(rp.bp.bopts, tp.shift, expr.NewRowContext(tp.opLayout, []expr.Value{storedDate(stored)}), rp.params, rp.reg)
	rd, isRD := v.(expr.DateValue)
	days, dayOK := int64(0), err == nil && isRD
	if dayOK {
		days, dayOK = dateEpochDays(rd)
	}
	if ls != nil {
		ls.memoSet, ls.memoKey, ls.memoDays, ls.memoOK = true, stored, days, dayOK
	}
	return days, dayOK
}

// storedDate returns the [expr.DateValue] a stored Date of the given day count
// reads as: the conversion internal/temporalprop.ToExpr applies to a
// lpg.TemporalDate, so the shift sees the value the boxed path reads.
func storedDate(days int64) expr.DateValue {
	u := time.Unix(days*86400, 0).UTC()
	return expr.NewDate(u.Year(), int(u.Month()), u.Day())
}

// newRowDatePred returns the leaf `varName.prop op od` for the node variable
// varName at column col: a [typedPredPropCmp] when od is an unshifted node
// property (rmp #3352), a [typedPredRowDate] otherwise.
func newRowDatePred(varName string, col int, op, prop string, od rowDateOperand) typedPred {
	kind := typedPredRowDate
	if od.prop != "" && od.shift == nil {
		kind = typedPredPropCmp
	}
	tp := typedPred{
		kind: kind, varName: varName, col: col, op: op, prop: prop,
		opVar: od.name, opProp: od.prop, opCol: od.col, shift: od.shift,
	}
	if od.shift != nil {
		// The shift is evaluated against the operand variable alone.
		tp.opLayout = expr.NewRowLayout([]string{od.name})
	}
	return tp
}
