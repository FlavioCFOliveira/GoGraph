package cypher

// bound_end_plan.go — a hop of a MATCH that ends at a bound node, walked from that node
// (rmp #3897).
//
//	MATCH (v:V {k: 1}) MATCH (c:C)-[:R]->(v)
//
// The translator starts a pattern at its first node, so this is a join: scan C, walk the
// relationships of every c, keep those that end at v. The plan of the same pattern
// written from its bound end, `(v)<-[:R]-(c:C)`, walks the relationships of v alone. The
// two return the same rows in another order, as in [mirrorAnchorSite], whose
// candidates, gate and switch (EngineOptions.DisableAnchorSwap) this shape shares.
//
// Which reads less depends on the counts of the store, which the translator does not
// have, so it is decided for each execution ([boundEndWins]). In a plan that runs once
// for each row the translator decides (cypher/ir/path_anchor.go).

import (
	"math"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
)

// boundEndTag is the tag of the Argument of a mirrored bound end. One is enough: the
// outer arm of such a site is a scan, and the inner arm has no other Argument, so no two
// of them are ever open at once.
const boundEndTag = math.MaxUint32

// boundEnd is what an [anchorSite] of this shape has besides its hop.
type boundEnd struct {
	outer ir.LogicalPlan // binds toVar once for each node: a scan, filtered or projected
	// selective says that outer compares a property or the id of the bound node for
	// equality with a constant.
	selective bool
}

// matchBoundEnd recognises
//
//	Selection{toVar = exp.ToVar}
//	  Apply
//	    outer: Selection* or Projection* over NodeByLabelScan{toVar, toLabel}
//	    inner: Expand{fromVar, [relType], IntoVar: toVar} over a bare scan of fromVar
//
// The outer arm binds toVar to each node at most once, which is what lets the counts
// of the store bound the cost. A longer path, a named one and one that must differ from
// the relationships of an earlier path of the clause are declined.
func matchBoundEnd(sel *ir.Selection) (anchorSite, bool) {
	eq, ok := sel.PredicateExpr.(*ast.BinaryOp)
	if !ok || eq.Operator != "=" {
		return anchorSite{}, false
	}
	apply, ok := sel.Child.(*ir.Apply)
	if !ok || apply.Disjoint != nil {
		return anchorSite{}, false
	}
	exp, ok := apply.Inner.(*ir.Expand)
	if !ok || exp.IntoVar == "" || exp.PathVar != "" || len(exp.RelTypes) != 1 || len(exp.SiblingRelVars) != 0 ||
		!equatesVars(eq, exp.IntoVar, exp.ToVar) {
		return anchorSite{}, false
	}
	site := anchorSite{topSel: sel, exp: exp, relType: exp.RelTypes[0],
		fromVar: exp.FromVar, mirrorFrom: exp.FromVar, toVar: exp.IntoVar, end: &boundEnd{outer: apply.Outer}}
	switch scan := exp.Child.(type) {
	case *ir.NodeByLabelScan:
		site.scan, site.fromLabel, ok = scan, scan.Label, scan.NodeVar == exp.FromVar
	case *ir.AllNodesScan:
		ok = scan.NodeVar == exp.FromVar
	default:
		ok = false
	}
	if !ok || !site.end.bind(&site) {
		return anchorSite{}, false
	}
	return site, true
}

// equatesVars reports whether eq compares the variables a and b.
func equatesVars(eq *ast.BinaryOp, a, b string) bool {
	l, okL := eq.Left.(*ast.Variable)
	r, okR := eq.Right.(*ast.Variable)
	return okL && okR && (l.Name == a && r.Name == b || l.Name == b && r.Name == a)
}

// bind reads the outer arm: it sets the label of the bound node in site and reports
// whether the arm has the shape [matchBoundEnd] describes.
func (b *boundEnd) bind(site *anchorSite) bool {
	for p := b.outer; ; {
		switch n := p.(type) {
		case *ir.Selection:
			if n.PredicateExpr == nil {
				return false
			}
			for _, c := range splitConjuncts(n.PredicateExpr) {
				b.selective = b.selective || isConstantKeyOf(c, site.toVar)
			}
			p = n.Child
		case *ir.Projection:
			if !passesVar(n, site.toVar) {
				return false
			}
			p = n.Child
		case *ir.NodeByLabelScan:
			site.toLabel = n.Label
			return n.NodeVar == site.toVar && n.Label != ""
		default:
			return false
		}
	}
}

// passesVar reports whether v is a column of p with the value it has below p.
func passesVar(p *ir.Projection, v string) bool {
	for i := range p.Items {
		if p.Items[i].Name == v {
			x, ok := p.Items[i].Expr.(*ast.Variable)
			return ok && x.Name == v
		}
	}
	return false
}

// isConstantKeyOf reports whether e compares a property or the id of the variable v for
// equality with a value that reads no variable.
func isConstantKeyOf(e ast.Expression, v string) bool {
	eq, ok := e.(*ast.BinaryOp)
	if !ok || eq.Operator != "=" {
		return false
	}
	isKey := func(e ast.Expression) bool {
		var of ast.Expression
		switch k := e.(type) {
		case *ast.Property:
			of = k.Receiver
		case *ast.FunctionInvocation:
			if len(k.Args) == 1 && len(k.Namespace) == 0 && (strings.EqualFold(k.Name, "id") || strings.EqualFold(k.Name, "elementId")) {
				of = k.Args[0]
			}
		}
		x, ok := of.(*ast.Variable)
		return ok && x.Name == v
	}
	isConstant := func(e ast.Expression) bool {
		switch e.(type) {
		case *ast.Parameter, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral:
			return true
		}
		return false
	}
	return isKey(eq.Left) && isConstant(eq.Right) || isKey(eq.Right) && isConstant(eq.Left)
}

// mirrorBoundEnd returns the plan the translator makes of the hop of s written from its
// bound end: for each row of the outer arm, the relationships of toVar, and the label of
// the node at the other end above them.
func mirrorBoundEnd(s *anchorSite) ir.LogicalPlan {
	from := s.mirrorFrom
	if from == "" {
		from = s.fromVar
	}
	var inner ir.LogicalPlan = ir.NewExpand(s.toVar, s.exp.RelVar, []string{s.relType},
		reverseSingleEdgeDir(s.exp.Direction), from, ir.NewArgumentWithTag([]string{s.toVar}, boundEndTag))
	if s.fromLabel != "" {
		inner = anchorLabelSelection(from, s.fromLabel, inner)
	}
	return ir.NewCorrelatedApplyWithTag(s.end.outer, inner, boundEndTag)
}

// boundEndWins reports whether the hop of s is cheaper from its bound end. Both hold:
//
//   - the bound label has no more relationships of the type than the written plan reads
//     nodes and relationships. The walk can then not read more, whichever nodes the outer
//     arm keeps, because it keeps each at most once;
//   - the expected cost is at most half that of the written plan, in the units of
//     [anchorSwapNodeCost]. An outer arm that selects by a constant key is expected to
//     keep one node of average degree, any other to keep all.
//
// The numbers of relationships are estimates: each is taken at the end of its error interval that
// speaks for the written plan ([relEstimate]). One that is not known keeps the written plan.
func boundEndWins(s *anchorSite, labelSrc labelResolverIface) bool {
	written, walked := count.Out, count.In
	switch s.exp.Direction {
	case ir.DirectionOutgoing:
	case ir.DirectionIncoming:
		written, walked = count.In, count.Out
	default:
		return false // no counter covers both directions
	}
	scanned := estimate{source: estExact} // the store count of all nodes is not read: 0 understates the written plan
	if s.fromLabel != "" {
		scanned = labelCardinalityEstimate(labelSrc, s.fromLabel)
	}
	bound := labelCardinalityEstimate(labelSrc, s.toLabel)
	if scanned.source != estExact || planStaysDefault(bound) {
		return false // before the degrees, which can cost a sample
	}
	writtenRels := degreeCardinalityEstimate(labelSrc, s.fromLabel, s.relType, written)
	walkedRels := degreeCardinalityEstimate(labelSrc, s.toLabel, s.relType, walked)
	if planStaysDefault(writtenRels.estimate, walkedRels.estimate) {
		return false
	}
	if walkedRels.high > scanned.rows+writtenRels.low {
		return false
	}
	starts, hops := bound.rows, walkedRels.high
	if s.end.selective && starts > 1 {
		starts, hops = 1, hops/starts
	}
	perHop := float64(anchorSwapEdgeCost)
	if walked == count.In {
		perHop += anchorSwapProbeBase + anchorSwapProbeCost*probeDepthEstimate(writtenRels.high)
	}
	cost := anchorSwapEdgeCost*starts + perHop*hops
	return cost*anchorSwapMargin <= anchorSwapNodeCost*scanned.rows+anchorSwapEdgeCost*writtenRels.low
}
