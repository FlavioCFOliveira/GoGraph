package cypher

// product_filter_plan.go — filters below a Cartesian product (rmp #3825).
//
// # Problem
//
// The translator places the WHERE of a MATCH above the whole pattern, so
//
//	MATCH (a), (b) WHERE id(a) = $s AND id(b) = $d RETURN a, b
//
// was planned as Selection(…, Apply(scan a, scan b)) and evaluated the
// predicate once per PAIR of nodes: 550 ms at 800 nodes. This pass moves every
// conjunct that reads one arm of the product into that arm:
//
//	Apply(Selection(id(a) = $s, scan a), Selection(id(b) = $d, scan b))
//
// # Why the result is identical
//
//   - ROWS. A conjunct over variables of one arm has the same value on every pair
//     that shares that arm's row, and a WHERE keeps a pair only when every
//     conjunct is true. Dropping the row first drops exactly those pairs.
//   - ERRORS. AND is evaluated left to right and stops at false, so moving a
//     conjunct changes which others are evaluated. The pass therefore acts only
//     when NO conjunct of the WHERE can raise ([totalConjunct], a closed list);
//     a function call, arithmetic, a subquery or a variable of unknown type
//     leaves the plan as it is. A missing parameter is refused before any row is
//     read, and no listed form is non-deterministic.
//   - ORDER. The nested loop reads the outer arm in order and, for each of its
//     rows, the inner arm in order. A filter in an arm removes rows and moves
//     none; an index seek an equality then enables presents node ids ascending,
//     as the scans do.
//   - WRITES. A conjunct moves within the reading part of one MATCH, below the
//     Eager that separates it from a conflicting write of the statement and
//     above the plan of the clauses before it.
//
// # Joins are left alone
//
// An equality between the arms over a labelled inner arm is a join the hash and
// index nested-loop joins serve ([tryBuildHashJoin],
// [tryBuildIndexNestedLoopJoin]). They recognise a Selection over an Apply of
// scans and never enumerate the product, so such a site keeps its shape.
//
// The pass is a pure function of the plan, runs once per cached plan, and moves
// parameters as AST nodes, never as values. It runs after the parameter types
// are inferred: inference reads a Selection directly over a labelled scan, and a
// moved `a.x = $p` must not start to refuse a parameter it accepted.

import (
	"reflect"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// arm names the side of an Apply a variable is bound on.
type arm uint8

const (
	armNone arm = iota
	armOuter
	armInner
)

// pushProductFilters moves the single-arm conjuncts of every Selection above a
// plain Apply into the arms. It mutates plan in place and returns its root, which
// changes when the root Selection is left without a conjunct, and whether
// anything moved.
func pushProductFilters(plan ir.LogicalPlan) (ir.LogicalPlan, bool) {
	changed := false
	var spent map[*ir.Selection]bool
	for _, sel := range collectBoundKeySelections(plan) {
		apply, ok := sel.Child.(*ir.Apply)
		if !ok {
			continue
		}
		conjuncts := splitConjuncts(sel.PredicateExpr)
		rest := pushIntoArms(apply, conjuncts)
		switch len(rest) {
		case len(conjuncts):
			continue
		case 0:
			// The Selection stays correct, only redundant, until it is unlinked.
			if spent == nil {
				spent = make(map[*ir.Selection]bool, 1)
			}
			spent[sel] = true
		default:
			sel.PredicateExpr = conjunction(rest)
			sel.Predicate = sel.PredicateExpr.String()
		}
		changed = true
	}
	if spent != nil {
		plan = unlinkSelections(plan, spent)
	}
	return plan, changed
}

// pushIntoArms moves the conjuncts that read one arm of apply into it and returns
// the others. It moves none when a conjunct can raise, or when an equality joins
// the arms and the inner one is a labelled scan.
func pushIntoArms(apply *ir.Apply, conjuncts []ast.Expression) []ast.Expression {
	sides := make([]arm, len(conjuncts))
	joined := false
	for i, c := range conjuncts {
		left, right, ok := totalConjunct(c)
		if !ok {
			return conjuncts
		}
		l, okL := armOf(apply, left)
		r, okR := armOf(apply, right)
		switch {
		case !okL || !okR:
			return conjuncts
		case l == r || r == armNone:
			sides[i] = l
		case l == armNone:
			sides[i] = r
		default:
			bin, isBin := c.(*ast.BinaryOp)
			joined = joined || isBin && bin.Operator == "="
		}
	}
	if joined && labelledScan(apply.Inner) {
		return conjuncts
	}
	var outer, inner, rest []ast.Expression
	for i, c := range conjuncts {
		switch sides[i] {
		case armOuter:
			outer = append(outer, c)
		case armInner:
			inner = append(inner, c)
		default:
			rest = append(rest, c)
		}
	}
	apply.Outer = filterArm(apply.Outer, outer)
	apply.Inner = filterArm(apply.Inner, inner)
	return rest
}

// filterArm applies conjuncts, none of which can raise, to an arm: inside it when
// it is itself a product, on top of it otherwise. Each conjunct becomes a
// Selection of its own, as an inline property map does, so that the seeks, which
// recognise one comparison over a scan, see the first.
func filterArm(p ir.LogicalPlan, conjuncts []ast.Expression) ir.LogicalPlan {
	if len(conjuncts) == 0 {
		return p
	}
	if product, ok := p.(*ir.Apply); ok {
		conjuncts = pushIntoArms(product, conjuncts)
		if len(conjuncts) == 0 {
			return p
		}
		// What is left relates the arms: one predicate, for the joins to read.
		conjuncts = []ast.Expression{conjunction(conjuncts)}
	}
	for _, c := range conjuncts {
		p = ir.NewSelectionExpr(c.String(), c, p)
	}
	return p
}

// totalConjunct reports whether e has a value, possibly null, for every value of
// its operands, and returns the variable each operand reads ("" for none). The
// list is closed: a form that is not on it may raise.
func totalConjunct(e ast.Expression) (left, right string, ok bool) {
	switch n := e.(type) {
	case *ast.BinaryOp:
		switch n.Operator {
		case "=", "<>", "<", "<=", ">", ">=":
			left, okL := totalOperand(n.Left)
			right, okR := totalOperand(n.Right)
			return left, right, okL && okR
		}
	case *ast.UnaryOp:
		if n.Operator == "IS NULL" || n.Operator == "IS NOT NULL" {
			left, ok = totalOperand(n.Operand)
			return left, "", ok
		}
	}
	return "", "", false
}

// totalOperand reports whether evaluating e cannot raise, provided the variable it
// returns is bound to a node or a relationship ([armOf] checks that).
func totalOperand(e ast.Expression) (variable string, ok bool) {
	switch n := e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		return "", true
	case *ast.Variable:
		return n.Name, true
	case *ast.Property:
		if v, isVar := n.Receiver.(*ast.Variable); isVar {
			return v.Name, true
		}
	case *ast.FunctionInvocation:
		if n.Builtin() == "id" && !n.Distinct && len(n.Args) == 1 {
			if v, isVar := n.Args[0].(*ast.Variable); isVar {
				return v.Name, true
			}
		}
	}
	return "", false
}

// armOf returns the arm of apply that binds name to a node or a relationship;
// ok is false when neither does. The empty name reads no arm.
func armOf(apply *ir.Apply, name string) (side arm, ok bool) {
	switch {
	case name == "":
		return armNone, true
	case bindsEntity(apply.Inner, name):
		return armInner, true
	case bindsEntity(apply.Outer, name):
		return armOuter, true
	}
	return armNone, false
}

// bindsEntity reports whether p, through operators that pass their child's
// bindings on, binds name to a node or a relationship. It does not look below a
// projection, a write or an optional expansion: a name bound there may hold any
// value, a deleted entity included.
func bindsEntity(p ir.LogicalPlan, name string) bool {
	for {
		switch n := p.(type) {
		case *ir.AllNodesScan:
			return n.NodeVar == name
		case *ir.NodeByLabelScan:
			return n.NodeVar == name
		case *ir.Expand:
			if n.RelVar == name || n.ToVar == name {
				return true
			}
			p = n.Child
		case *ir.VarLengthExpand:
			// Its relationship variable is a list.
			if n.RelVar == name {
				return false
			}
			if n.ToVar == name || n.BindsFrom && n.FromVar == name {
				return true
			}
			p = n.Child
		case *ir.NamedPath:
			if n.PathName == name {
				return false
			}
			p = n.Child
		case *ir.Selection:
			p = n.Child
		case *ir.Apply:
			if bindsEntity(n.Inner, name) {
				return true
			}
			p = n.Outer
		case *ir.CorrelatedApply:
			if bindsEntity(n.Inner, name) {
				return true
			}
			p = n.Outer
		default:
			return false
		}
	}
}

// labelledScan reports whether p is a scan of one label under filters: the inner
// arm the joins accept.
func labelledScan(p ir.LogicalPlan) bool {
	for {
		sel, ok := p.(*ir.Selection)
		if !ok {
			break
		}
		p = sel.Child
	}
	scan, ok := p.(*ir.NodeByLabelScan)
	return ok && scan.Label != ""
}

// conjunction joins conjuncts, of which there is at least one, with AND.
func conjunction(conjuncts []ast.Expression) ast.Expression {
	out := conjuncts[0]
	for _, c := range conjuncts[1:] {
		out = &ast.BinaryOp{Operator: "AND", Left: out, Right: c}
	}
	return out
}

// unlinkSelections replaces every Selection of spent in p by its child.
func unlinkSelections(p ir.LogicalPlan, spent map[*ir.Selection]bool) ir.LogicalPlan {
	for {
		sel, ok := p.(*ir.Selection)
		if !ok || !spent[sel] {
			break
		}
		p = sel.Child
	}
	for _, f := range planChildFields(p) {
		child, ok := f.Interface().(ir.LogicalPlan)
		if !ok {
			continue
		}
		if repl := unlinkSelections(child, spent); repl != child {
			f.Set(reflect.ValueOf(repl))
		}
	}
	return p
}
