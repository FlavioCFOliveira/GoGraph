package cypher

// scanned_nodes.go — the variables whose integer cells are nodes for certain (rmp #4180).
//
// A row carries a node as its id, which has the type of an integer of the user, so the
// reader of a node variable asks the store whether the id names a node. The answer is
// known when nothing but a scan, a seek or an expansion of the statement binds the name:
// these give only nodes that the statement's snapshot sees, and that snapshot does not
// change under a statement that reads. The question stays wherever this is not proved.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// scannedNodesKey is the key of the names of a plan in the memo of its cache entry.
type scannedNodesKey struct{}

// scannedNodes returns the names for which an integer in their column is a node of the
// statement's snapshot, nil for none. The result is read-only.
//
// There are some only in a build that reads at a pinned snapshot and for the cached plan
// itself ([buildOpts.unreadRelRoot]), which leaves out writing statements, the body of a
// subquery, whose outer names come from elsewhere, and `CALL { … } IN TRANSACTIONS`, whose
// rows come from other snapshots. The plan is walked once for each cache entry: the names
// are kept in its memo, beside the analyses of its expressions.
func (b *buildOpts) scannedNodes() map[string]struct{} {
	if !b.pinnedRead || b.unreadRelRoot == nil || b.scalarUseMemo == nil {
		return nil
	}
	v, ok := b.scalarUseMemo.refs.Load(scannedNodesKey{})
	if !ok {
		v, _ = b.scalarUseMemo.refs.LoadOrStore(scannedNodesKey{}, scannedNodeVars(b.unreadRelRoot))
	}
	names, _ := v.(map[string]struct{})
	return names
}

// scannedNodeVars returns the variables of plan that only scans, seeks and expansions bind,
// or a renaming of such variables. A name with any other binding anywhere in the plan is
// left out, whatever the scope. It returns nil for a plan with an operator that writes, that
// runs a CALL subquery, or that it does not know. The result is read-only.
func scannedNodeVars(plan ir.LogicalPlan) map[string]struct{} {
	w := scannedNodeWalk{node: map[string]struct{}{}, other: map[string]struct{}{}, alias: map[string][]string{}}
	if !w.walk(plan) {
		return nil
	}
	for name := range w.alias {
		w.node[name] = struct{}{}
	}
	// A name goes when it, or a variable it renames, can hold anything else. The names that
	// rename a dropped one are looked at once for each drop.
	readers := map[string][]string{}
	var drop []string
	for name := range w.other {
		drop = append(drop, name)
	}
	for name, sources := range w.alias {
		for _, src := range sources {
			readers[src] = append(readers[src], name)
			if _, ok := w.node[src]; !ok {
				drop = append(drop, src) // nothing in the plan binds it
			}
		}
	}
	gone := map[string]struct{}{}
	for len(drop) > 0 {
		name := drop[len(drop)-1]
		drop = drop[:len(drop)-1]
		if _, ok := gone[name]; ok {
			continue
		}
		gone[name] = struct{}{}
		delete(w.node, name)
		drop = append(drop, readers[name]...)
	}
	return w.node
}

// scannedNodeWalk collects how a plan binds each name.
type scannedNodeWalk struct {
	node  map[string]struct{} // by a scan, a seek or an expansion
	other map[string]struct{} // by anything else
	alias map[string][]string // as another name of these variables
}

// walk collects the bindings of p and of what is below it, and reports whether it knows
// every operator.
func (w *scannedNodeWalk) walk(p ir.LogicalPlan) bool { // one case per operator
	switch n := p.(type) {
	case nil:
		return true
	case *ir.AllNodesScan:
		w.nodes(n.NodeVar)
	case *ir.NodeByLabelScan:
		w.nodes(n.NodeVar)
	case *ir.NodeByIndexSeek:
		w.nodes(n.NodeVar)
	case *ir.NodeByIndexRangeScan:
		w.nodes(n.NodeVar)
	case *ir.Expand:
		w.nodes(n.ToVar)
		w.others(n.RelVar, n.PathVar)
	case *ir.OptionalExpand:
		w.nodes(n.ToVar)
		w.others(n.RelVar)
	case *ir.VarLengthExpand:
		w.nodes(n.ToVar)
		w.others(n.RelVar, n.PathVar, n.ListVar)
		if n.BindsFrom {
			w.others(n.FromVar) // from the list of relationships, not from a scan
		}

	case *ir.Projection:
		for i := range n.Items {
			w.rename(n.Items[i].Name, n.Items[i].Expr)
		}
	case *ir.EagerAggregation:
		for i, name := range n.GroupBy {
			if i < len(n.GroupByExprs) {
				w.rename(name, n.GroupByExprs[i])
			} else {
				w.others(name)
			}
		}
		for i := range n.Aggregates {
			w.others(n.Aggregates[i].OutputName)
		}

	case *ir.ProjectEndpoints:
		w.others(n.StartVar, n.EndVar) // of a relationship that may be a value of the row
	case *ir.ShortestPath:
		w.others(n.PathVar, n.RelVar)
	case *ir.NamedPath:
		w.others(n.PathName)
	case *ir.Unwind:
		w.others(n.ElementVar)
	case *ir.RollUpApply:
		w.others(n.CollectVar)
	case *ir.ProcedureCall:
		w.others(n.YieldVars...)

	// These bind nothing of their own.
	case *ir.Apply, *ir.CorrelatedApply, *ir.OptionalApply, *ir.SemiApply, *ir.AntiSemiApply,
		*ir.Union, *ir.UnionAll, *ir.Argument, *ir.ProduceResults, *ir.Selection, *ir.Sort, *ir.Top,
		*ir.Limit, *ir.Skip, *ir.Distinct, *ir.Eager, *ir.EntityCheck:

	default:
		return false
	}
	for _, c := range p.Children() {
		if !w.walk(c) {
			return false
		}
	}
	return true
}

func (w *scannedNodeWalk) nodes(name string) { w.node[name] = struct{}{} }

func (w *scannedNodeWalk) others(names ...string) {
	for _, name := range names {
		w.other[name] = struct{}{}
	}
}

// rename records that the item e gives name its value.
func (w *scannedNodeWalk) rename(name string, e ast.Expression) {
	switch v, ok := e.(*ast.Variable); {
	case !ok:
		w.others(name)
	case v.Name != name:
		w.alias[name] = append(w.alias[name], v.Name)
	}
}
