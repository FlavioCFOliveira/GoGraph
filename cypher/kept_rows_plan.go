package cypher

// kept_rows_plan.go — which part of a join's inner plan depends on one node alone (rmp #4143).
// What is done with it, and why that is right: kept_rows.go.

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// keptPart is the part of the inner plan of a join whose rows are kept for each node of hub.
type keptPart struct {
	top      ir.LogicalPlan // the highest operator of the part
	hub      string
	readsHub bool     // a filter of the part reads the hub, not only its identity
	nodes    []string // the nodes that the hops of the part bind
	arg      *exec.Argument
	col      int   // of hub in the outer row
	width    int   // of the outer row
	cols     []int // the columns behind width that hold nodes whose properties are read
}

// keptPartOf returns the largest part of the inner plan of p that depends on one node of the outer
// row, with its identity as the only thing that it takes from there, or nil.
//
// The inner plan must be made of hops and filters down to the leaf that gives the outer row; an
// operator that is not known here may hold state, call a procedure or write. The lowest hop says
// which node is the hub. The part goes up from there while an operator reads the hub and what the
// part itself binds, and no filter calls what can answer differently the next time. It is nil
//
//   - when the operator above it is a hop that ends at a bound node: the builder may make one
//     operator of the two hops ([tryFuseCyclicIntersect]);
//   - when each hub comes once ([bindsOnce]): there is nothing to give again.
func keptPartOf(p *ir.CorrelatedApply) *keptPart {
	var buf [8]ir.LogicalPlan
	chain := buf[:0]
	for at := p.Inner; ; {
		switch n := at.(type) {
		case *ir.Expand:
			chain, at = append(chain, n), n.Child
			continue
		case *ir.Selection:
			if n.PredicateExpr == nil || n.InSearch {
				return nil
			}
			chain, at = append(chain, n), n.Child
			continue
		case *ir.Argument:
			if n.Tag != p.ArgTag {
				return nil
			}
		default:
			return nil
		}
		break
	}
	part := &keptPart{}
	var bound []string // by the part
	for i := len(chain) - 1; i >= 0; i-- {
		if hop, ok := chain[i].(*ir.Expand); ok {
			part.hub, bound = hop.FromVar, append(make([]string, 0, 2+3*i), hop.FromVar)
			break
		}
	}
	if part.hub == "" {
		return nil
	}
	reads := func(name string) bool { return slices.Contains(bound, name) }
walk:
	for i := len(chain) - 1; i >= 0; i-- {
		switch n := chain[i].(type) {
		case *ir.Expand:
			if !reads(n.FromVar) || n.IntoVar != "" && !reads(n.IntoVar) || slices.ContainsFunc(n.SiblingRelVars, func(r string) bool { return !reads(r) }) {
				if part.top == nil || n.IntoVar != "" {
					return nil
				}
				break walk
			}
			if n.ToVar != "" {
				part.nodes, bound = append(part.nodes, n.ToVar), append(bound, n.ToVar)
			}
			if n.RelVar != "" {
				bound = append(bound, n.RelVar)
			}
			part.top = n
		case *ir.Selection:
			ofHub, ok := repeatableOver(n.PredicateExpr, reads, part.hub)
			if !ok {
				if part.top == nil {
					return nil // every row of the hops depends on it
				}
				break walk
			}
			part.readsHub = part.readsHub || ofHub
			if part.top != nil {
				part.top = n
			}
		}
	}
	if part.top != p.Inner {
		// Only a filter asks for the part below it ([buildOpts.keepRows]).
		if i := slices.Index(chain, part.top); i < 1 {
			return nil
		} else if _, ok := chain[i-1].(*ir.Selection); !ok {
			return nil
		}
	}
	if bindsOnce(p.Outer, part.hub) {
		return nil
	}
	return part
}

// repeatableOver reports whether e gives the same answer each time for the same values of the
// variables that reads admits, and reads no other; ofHub is that it reads hub.
func repeatableOver(e ast.Expression, reads func(string) bool, hub string) (ofHub, ok bool) {
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.Variable:
			if !reads(x.Name) {
				return false, false
			}
			ofHub = ofHub || x.Name == hub
		case *ast.FunctionInvocation:
			if changesInStatement(x) {
				return false, false
			}
		default:
			if !ast.ReadsPartsOnly(n) {
				return false, false
			}
		}
	}
	return ofHub, true
}

// bindsOnce reports whether the rows of p hold each node in name at most once: it is the only key
// of a grouping, or the variable of a scan that nothing has multiplied. false means not known.
func bindsOnce(p ir.LogicalPlan, name string) bool {
	for {
		switch n := p.(type) {
		case *ir.Selection:
			p = n.Child
		case *ir.EntityCheck:
			p = n.Child
		case *ir.Sort:
			p = n.Child
		case *ir.Top:
			p = n.Child
		case *ir.Limit:
			p = n.Child
		case *ir.Skip:
			p = n.Child
		case *ir.Distinct:
			if of, ok := n.Child.(*ir.Projection); ok && len(of.Items) == 1 && of.Items[0].Name == name {
				return true
			}
			p = n.Child
		case *ir.Projection:
			i := slices.IndexFunc(n.Items, func(it ir.ProjectionItem) bool { return it.Name == name })
			if i < 0 {
				return false
			}
			v, ok := n.Items[i].Expr.(*ast.Variable)
			if !ok {
				return false
			}
			p, name = n.Child, v.Name
		case *ir.EagerAggregation:
			return len(n.GroupBy) == 1 && n.GroupBy[0] == name
		case *ir.NodeByLabelScan:
			return n.NodeVar == name
		case *ir.AllNodesScan:
			return n.NodeVar == name
		default:
			return false
		}
	}
}

// keptPartFor finds the part of p that keeps its rows, for the build of the inner plan that
// follows, and returns nil when there is none. arg is the leaf of the inner plan and schema has the
// columns of the outer row.
func (b *buildOpts) keptPartFor(p *ir.CorrelatedApply, arg *exec.Argument, schema map[string]int) *keptPart {
	if b == nil || !b.keepsRows {
		return nil
	}
	part := keptPartOf(p)
	if part == nil {
		return nil
	}
	col, ok := schema[part.hub]
	if !ok {
		return nil
	}
	part.arg, part.col, part.width = arg, col, b.columns(schema)
	b.kept = part
	return part
}

// keepRows returns op, built for plan, with a [keptRows] over it when plan is the top of the part
// that keeps its rows, else op.
func (b *buildOpts) keepRows(plan ir.LogicalPlan, op exec.Operator, walker nodeWalkerIface, schema map[string]int) exec.Operator {
	part := b.kept
	if part == nil || part.top != plan {
		return op
	}
	var g *lpg.ReadView[string, float64]
	if lw, ok := walker.(*lpgNodeWalker); ok {
		g = lw.g
	}
	if g == nil || pagedOf(g) == nil {
		return op
	}
	part.cols = nil
	if b.keepsNodes() {
		read := b.nodeUses().read
		for _, name := range part.nodes {
			if _, ok := read[name]; !ok {
				continue
			}
			if col, ok := schema[name]; ok && col >= part.width {
				part.cols = append(part.cols, col-part.width)
			}
		}
	}
	if b.keptMem == nil {
		b.keptMem = memtrack.NewSpare(b.memStmt, keptRowsMax, keptRowsShare)
	}
	return profileIntermediate(b, newKeptRows(op, part, pagedOf(g), nodeReadsOf(b, g), b.keptMem))
}
