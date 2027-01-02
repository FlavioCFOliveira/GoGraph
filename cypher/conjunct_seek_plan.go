package cypher

// conjunct_seek_plan.go — one indexed condition of a conjunction (rmp #4256).
//
// `WHERE n.k = $x AND n.v > 3` has one condition that an index answers and one that none does. The
// other recognisers take a predicate that is one equality or one key set, ranges over one property,
// or ranges over several indexed properties ([tryIndexIntersectionSeek]). This one is asked after them. It takes from
// the conjuncts the equality, the key set or the range with the fewest index entries, within the gate of
// every range seek ([pagedLabelBudget]), and the whole predicate stays as the filter above the seek.
//
// # Result-identity
//
// A conjunction is TRUE only where each of its conjuncts is, and a filter keeps a row only on TRUE. So
// the nodes that satisfy one conjunct hold every node that satisfies all, and the filter, which is
// that of the scan, decides on them. The nodes that the seek leaves out are never given to the filter. Where
// it would have failed on one of them, the scan fails and the seek does not: openCypher lets a plan evaluate a
// condition only for the nodes it reads, and the seeks of one numeric condition always did (rmp #4260). But a
// condition that is not the same each time it is evaluated, or that calls a procedure or a function of
// the host not declared pure, is evaluated for every node, as the scan does ([leavesNodesOut], rmp #4264).

import (
	"context"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// maxSeekConjuncts bounds the conjuncts that are looked at. The rest are left to the filter.
const maxSeekConjuncts = 16

// tryConjunctSeek returns the seek of one conjunct of sel's predicate, which replaces the scan of label
// under sel. With a USING INDEX hint it takes only the property of the hint, whatever the count.
func tryConjunctSeek(ctx context.Context, sel *ir.Selection, idxMgr *index.Manager, g *lpg.ReadView[string, float64], label, nodeVar string, params map[string]expr.Value, prefixSeek bool, hint *planHint) (exec.Operator, bool) {
	and, ok := sel.PredicateExpr.(*ast.BinaryOp)
	ps := pagedOf(g)
	if !ok || !equalFoldAnd(and.Operator) || ps == nil {
		return nil, false // before any allocation: this is asked of every filter over a scan
	}
	var buf [maxSeekConjuncts]ast.Expression
	conjuncts := appendConjuncts(buf[:0], and)
	allowed := func(prop string) bool { return hint == nil || hint.prop == prop }

	// The ranges, one for each property, and the key sets.
	var ranges []indexedRange
	type keySet struct {
		prop string
		keys []expr.Value
		vals []lpg.PropertyValue
	}
	var sets []keySet
	budget := uint64(math.MaxUint64 / 2)
	if hint == nil {
		if budget, ok = pagedLabelBudget(ctx, ps, label); !ok {
			return nil, false
		}
	}
	for _, c := range conjuncts {
		if r, ok := indexedRangeOf(c, nodeVar, label, idxMgr, params, prefixSeek); ok && allowed(r.propKey) {
			known := false
			for i := range ranges {
				if known = ranges[i].propKey == r.propKey; known {
					ranges[i].narrow(&r)
					break
				}
			}
			if !known {
				ranges = append(ranges, r)
			}
			continue
		}
		var s keySet
		if prop, key, ok := extractEqFromAST(c, nodeVar, params); ok {
			s.prop, s.keys = prop, []expr.Value{key}
		} else if n, ok := seekSetSize(c, params); ok && uint64(n) <= budget {
			if s.prop, s.keys, ok = extractKeySetFromAST(c, nodeVar, params); !ok {
				continue
			}
		}
		if s.prop == "" || !allowed(s.prop) || !hasSeekSetIndex(idxMgr, label, s.prop) {
			continue
		}
		if s.keys, s.vals, ok = seekSetKeys(s.keys); ok {
			sets = append(sets, s)
		}
	}
	if len(ranges)+len(sets) == 0 || !leavesNodesOut(and) {
		return nil, false
	}

	// The conjunct with the fewest entries. Each count ends where it cannot be the fewest any more.
	var best exec.Operator
	for i := range ranges {
		if part, ok := ranges[i].conjunct(ctx, label, budget, ps); ok {
			budget = part.count
			best = pagedRangeScan(ps, label, part.propKey, part.index.Lo, part.index.Hi)
		}
	}
	for i := range sets {
		n, ok := pagedPostingCount(ctx, ps, label, sets[i].prop, sets[i].vals, budget)
		if ok && (best == nil || n < budget) {
			budget = n
			best = newPagedSeekSet(ps, label, sets[i].prop, leafLabels{}, sets[i].keys)
		}
	}
	return best, best != nil
}

// appendConjuncts appends the conjuncts of e to dst, as many as its capacity holds.
func appendConjuncts(dst []ast.Expression, e ast.Expression) []ast.Expression {
	if op, ok := e.(*ast.BinaryOp); ok && equalFoldAnd(op.Operator) {
		return appendConjuncts(appendConjuncts(dst, op.Left), op.Right)
	}
	if len(dst) < cap(dst) {
		dst = append(dst, e)
	}
	return dst
}

// leavesNodesOut reports whether e need not be evaluated for a node that another condition beside it
// excludes: no call in it can answer differently the next time or have an effect.
func leavesNodesOut(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.FunctionInvocation:
			if changesInStatement(x) {
				return false
			}
		case *ast.Call:
			return false
		}
	}
	return true
}

// isTotalPredicate reports whether e is of a form that gives TRUE, FALSE or NULL for every node that
// nodeVar can be, and never fails: comparisons, string tests, IN over a list and tests for NULL, whose operands
// are constants and properties of the node, and what NOT, AND, OR and XOR make of these.
func isTotalPredicate(e ast.Expression, nodeVar string, params map[string]expr.Value) bool {
	switch x := e.(type) {
	case *ast.BoolLiteral, *ast.NullLiteral:
		return true
	case *ast.LabelPredicate:
		v, ok := x.Receiver.(*ast.Variable)
		return ok && v.Name == nodeVar
	case *ast.UnaryOp:
		switch x.Operator {
		case "NOT":
			return isTotalPredicate(x.Operand, nodeVar, params)
		case "IS NULL", "IS NOT NULL":
			return isTotalOperand(x.Operand, nodeVar)
		}
	case *ast.BinaryOp:
		switch x.Operator {
		case "AND", "OR", "XOR":
			return isTotalPredicate(x.Left, nodeVar, params) && isTotalPredicate(x.Right, nodeVar, params)
		case "=", "<>", "<", "<=", ">", ">=", "CONTAINS", startsWithOp, "ENDS WITH":
			return isTotalOperand(x.Left, nodeVar) && isTotalOperand(x.Right, nodeVar)
		case "IN":
			return isTotalOperand(x.Left, nodeVar) && isTotalList(x.Right, nodeVar, params)
		}
	}
	return false
}

// isTotalOperand reports whether e is a constant or a property of the node. A parameter that the
// statement was not given is refused before it runs.
func isTotalOperand(e ast.Expression, nodeVar string) bool {
	switch x := e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		return true
	case *ast.Property:
		_, ok := propertyKeyOf(x, nodeVar)
		return ok
	}
	return false
}

// isTotalList reports whether e is a list of such operands, or a parameter that holds a list.
func isTotalList(e ast.Expression, nodeVar string, params map[string]expr.Value) bool {
	switch x := e.(type) {
	case *ast.Parameter:
		_, ok := params[x.Name].(expr.ListValue)
		return ok
	case *ast.ListLiteral:
		for _, el := range x.Elements {
			if !isTotalOperand(el, nodeVar) {
				return false
			}
		}
		return true
	}
	return false
}
