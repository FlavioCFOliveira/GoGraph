package cypher

// vle_prune_plan.go — the planner half of the endpoint-pruning variable-length
// expand (rmp #2164); the operator half and its correctness argument are in
// cypher/exec/varlen_prune.go.
//
// # What qualifies
//
// A variable-length expand may stop enumerating paths and return each reachable
// destination once only when nothing downstream can tell the difference. Three
// things could tell it, and each is excluded structurally:
//
//   - The PATH. The expand binds no path variable, and its relationship
//     variable — synthetic for an anonymous relationship, or user-named — is
//     referenced by no expression between the expand and the multiplicity
//     barrier described below. The relationship-uniqueness checks the
//     translator adds for comma-separated patterns are such expressions, so a
//     clause whose other patterns must avoid this expand's relationships is
//     declined by the same rule. The expand also excludes no relationship bound
//     elsewhere (ExcludedRelVars), and its lower bound is at most 1, the two
//     conditions under which the operator's node search is exact.
//   - The MULTIPLICITY. Between the expand and a barrier that collapses
//     duplicates, the only operators are row-wise ones that neither drop nor
//     multiply rows by position: Selection, Projection and the inner side of a
//     CorrelatedApply, with deterministic expressions only (a rand() would make
//     duplicates distinguishable). The barrier is a Distinct over at least one
//     such Projection — the Projection drops the expand's path column, which
//     Distinct would otherwise compare — or an aggregation whose every
//     aggregate is insensitive to multiplicity: count(DISTINCT x), min(x) or
//     max(x). sum and avg are excluded even with DISTINCT, because a different
//     arrival order can change a floating-point sum in its last bit.
//   - The ORDER. The pruned expand emits destinations in discovery order, not
//     path order, so the barrier's own output order can change. That is
//     conformant only where no operator above the barrier observes order,
//     which is exactly what [SuppressReorder] decides for the join-reorder
//     peepholes, so the barrier's ancestor chain must pass it.
//
// Anything not positively recognised declines: the cost of a missed rewrite is
// the old plan, never a wrong answer.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// collectPruneVLE returns the variable-length expands in plan that may use the
// endpoint-pruning traversal. It is a pure function of the plan, so it is
// computed once per plan-cache entry. A nil result means none qualifies.
func collectPruneVLE(root ir.LogicalPlan) map[*ir.VarLengthExpand]bool {
	if root == nil {
		return nil
	}
	var out map[*ir.VarLengthExpand]bool
	var stack []ir.LogicalPlan // ancestors, root first
	var walk func(ir.LogicalPlan)
	walk = func(p ir.LogicalPlan) {
		if p == nil {
			return
		}
		if vle := pruneBarrierTarget(p); vle != nil {
			spine := make([]ir.LogicalPlan, len(stack))
			for i := range stack {
				spine[i] = stack[len(stack)-1-i]
			}
			if !SuppressReorder(spine) {
				if out == nil {
					out = make(map[*ir.VarLengthExpand]bool, 1)
				}
				out[vle] = true
			}
		}
		stack = append(stack, p)
		for _, c := range p.Children() {
			walk(c)
		}
		stack = stack[:len(stack)-1]
	}
	walk(root)
	return out
}

// pruneBarrierTarget returns the variable-length expand below p that may be
// pruned when p is a qualifying multiplicity barrier, or nil.
func pruneBarrierTarget(p ir.LogicalPlan) *ir.VarLengthExpand {
	switch n := p.(type) {
	case *ir.Distinct:
		vle, sawProjection := pruneChainTarget(n.Child)
		if vle == nil || !sawProjection {
			return nil
		}
		if pruneChainReferences(n.Child, vle.RelVar) {
			return nil
		}
		return vle
	case *ir.EagerAggregation:
		vle, _ := pruneChainTarget(n.Child)
		if vle == nil || pruneChainReferences(n.Child, vle.RelVar) {
			return nil
		}
		if len(n.GroupByExprs) != len(n.GroupBy) {
			return nil
		}
		for _, e := range n.GroupByExprs {
			if e == nil || !pruneExprSafe(e, vle.RelVar) {
				return nil
			}
		}
		for i := range n.Aggregates {
			if !pruneAggregateSafe(&n.Aggregates[i], vle.RelVar) {
				return nil
			}
		}
		return vle
	}
	return nil
}

// pruneChainTarget descends from p through the row-wise operators a pruned
// expand may sit under and returns the qualifying expand it reaches, with
// whether a Projection was crossed on the way. Expression safety is checked
// here for everything but the relationship variable, which is known only once
// the expand is found; [pruneChainReferences] checks that.
func pruneChainTarget(p ir.LogicalPlan) (*ir.VarLengthExpand, bool) {
	sawProjection := false
	for {
		switch n := p.(type) {
		case *ir.Selection:
			if n.PredicateExpr == nil || !pruneExprSafe(n.PredicateExpr, "") {
				return nil, false
			}
			p = n.Child
		case *ir.Projection:
			for _, it := range n.Items {
				if it.Expr == nil || !pruneExprSafe(it.Expr, "") {
					return nil, false
				}
			}
			sawProjection = true
			p = n.Child
		case *ir.CorrelatedApply:
			p = n.Inner
		case *ir.VarLengthExpand:
			if n.PathVar != "" || len(n.ExcludedRelVars) != 0 || n.MinDepth > 1 || n.MinDepth < 0 {
				return nil, false
			}
			return n, sawProjection
		default:
			return nil, false
		}
	}
}

// pruneChainReferences reports whether any expression on the chain from p down
// to the expand references the variable name.
func pruneChainReferences(p ir.LogicalPlan, name string) bool {
	for {
		switch n := p.(type) {
		case *ir.Selection:
			if !pruneExprSafe(n.PredicateExpr, name) {
				return true
			}
			p = n.Child
		case *ir.Projection:
			for _, it := range n.Items {
				if !pruneExprSafe(it.Expr, name) {
					return true
				}
			}
			p = n.Child
		case *ir.CorrelatedApply:
			p = n.Inner
		default:
			return false
		}
	}
}

// pruneAggregateSafe reports whether aggregate a is insensitive to how many
// rows carry each value and to their order, and references no relVar.
func pruneAggregateSafe(a *ir.AggregateExpr, relVar string) bool {
	switch normaliseAggName(a.Function) {
	case "count":
		if !a.Distinct {
			return false
		}
	case "min", "max":
	default:
		return false
	}
	if a.SecondArgExpr != nil {
		return false
	}
	if a.ArgumentExpr == nil {
		return a.Argument != "" && a.Argument != relVar
	}
	return pruneExprSafe(a.ArgumentExpr, relVar)
}

// pruneExprSafe reports whether e is a deterministic row-wise expression that
// does not reference the variable relVar (no check when relVar is empty). It
// accepts an explicit set of node kinds and declines every other — pattern
// predicates, comprehensions, subqueries and map projections included — so an
// expression kind added to the grammar later declines until reviewed.
func pruneExprSafe(e ast.Expression, relVar string) bool {
	switch n := e.(type) {
	case nil:
		return true
	case *ast.Variable:
		return relVar == "" || n.Name != relVar
	case *ast.Parameter, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BoolLiteral, *ast.NullLiteral, *ast.OverflowIntLit:
		return true
	case *ast.Property:
		return pruneExprSafe(n.Receiver, relVar)
	case *ast.LabelPredicate:
		return pruneExprSafe(n.Receiver, relVar)
	case *ast.BinaryOp:
		return pruneExprSafe(n.Left, relVar) && pruneExprSafe(n.Right, relVar)
	case *ast.UnaryOp:
		return pruneExprSafe(n.Operand, relVar)
	case *ast.FunctionInvocation:
		if ir.IsNonDeterministicCall(n) || exprHasOrderSensitiveConstruct(n) {
			return false
		}
		for _, a := range n.Args {
			if !pruneExprSafe(a, relVar) {
				return false
			}
		}
		return true
	case *ast.SubscriptExpr:
		return pruneExprSafe(n.Expr, relVar) && pruneExprSafe(n.Index, relVar)
	case *ast.SliceExpr:
		return pruneExprSafe(n.Expr, relVar) && pruneExprSafe(n.From, relVar) && pruneExprSafe(n.To, relVar)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if !pruneExprSafe(el, relVar) {
				return false
			}
		}
		return true
	case *ast.MapLiteral:
		for _, v := range n.Values {
			if !pruneExprSafe(v, relVar) {
				return false
			}
		}
		return true
	case *ast.CaseExpression:
		if !pruneExprSafe(n.Subject, relVar) || !pruneExprSafe(n.ElseExpr, relVar) {
			return false
		}
		for _, alt := range n.Alternatives {
			if !pruneExprSafe(alt.Condition, relVar) || !pruneExprSafe(alt.Consequent, relVar) {
				return false
			}
		}
		return true
	}
	return false
}
