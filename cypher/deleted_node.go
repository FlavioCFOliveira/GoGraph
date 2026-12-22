package cypher

// deleted_node.go — reading a node a statement has deleted (rmp #3782).
//
// A row carries a node bound by a pattern as its raw id, and the reader upgrades
// the id to a node value. An id that resolves to no node is left as it is,
// because the same cell may hold an ordinary integer. In a statement that
// deletes, a row can outlive its node — `MATCH (a)--(b) DETACH DELETE a RETURN
// id(b)` deletes b on another row — and the raw id then reached the expression,
// or the caller, as a number.
//
// The plan tells the two apart: a variable every operator binds to a node holds a
// node. Such a cell becomes a node value marked Deleted, whose identity stays
// readable and whose properties and labels raise EntityNotFound, as a node the
// DELETE operator stamps does (TCK Return2 [15], [16]).

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// nodeVarsOfDelete returns the variables of plan that only ever bind nodes when
// plan deletes, and nil when it does not. The analysis is an allowlist: a name
// bound by an operator it does not know, or under two kinds, is left out.
func nodeVarsOfDelete(plan ir.LogicalPlan) map[string]struct{} {
	if !ir.ContainsDelete(plan) {
		return nil
	}
	w := nodeVarWalk{node: map[string]struct{}{}, other: map[string]struct{}{}, alias: map[string][]string{}}
	w.walk(plan)
	// An alias is a node when every variable it renames is; removing one name can
	// disqualify another, so repeat until nothing changes.
	for name := range w.alias {
		w.node[name] = struct{}{}
	}
	for name := range w.other {
		delete(w.node, name)
	}
	for changed := true; changed; {
		changed = false
		for name, sources := range w.alias {
			if _, ok := w.node[name]; !ok {
				continue
			}
			for _, src := range sources {
				if _, ok := w.node[src]; !ok {
					delete(w.node, name)
					changed = true
					break
				}
			}
		}
	}
	return w.node
}

// nodeVarWalk collects how a plan binds each name: as a node, as something else,
// or as a renaming of other names.
type nodeVarWalk struct {
	node, other map[string]struct{}
	alias       map[string][]string
}

func (w *nodeVarWalk) bindNode(name string)  { w.node[name] = struct{}{} }
func (w *nodeVarWalk) bindOther(name string) { w.other[name] = struct{}{} }

// bindExpr records name bound to the value of e.
func (w *nodeVarWalk) bindExpr(name string, e ast.Expression) {
	v, ok := e.(*ast.Variable)
	switch {
	case !ok:
		w.bindOther(name)
	case v.Name != name:
		w.alias[name] = append(w.alias[name], v.Name)
	}
}

func (w *nodeVarWalk) walk(p ir.LogicalPlan) { // one case per binding operator
	if p == nil {
		return
	}
	switch n := p.(type) {
	case *ir.AllNodesScan:
		w.bindNode(n.NodeVar)
	case *ir.NodeByLabelScan:
		w.bindNode(n.NodeVar)
	case *ir.NodeByIndexSeek:
		w.bindNode(n.NodeVar)
	case *ir.NodeByIndexRangeScan:
		w.bindNode(n.NodeVar)
	case *ir.Expand:
		w.bindOther(n.RelVar)
		w.bindNode(n.ToVar)
	case *ir.OptionalExpand:
		w.bindOther(n.RelVar)
		w.bindNode(n.ToVar)
	case *ir.VarLengthExpand:
		if n.BindsFrom {
			w.bindNode(n.FromVar)
		}
		w.bindOther(n.RelVar)
		w.bindOther(n.PathVar)
		w.bindNode(n.ToVar)
	case *ir.CreateNode:
		w.bindNode(n.NodeVar)
	case *ir.NamedPath:
		w.bindOther(n.PathName)
	case *ir.Projection:
		for i := range n.Items {
			w.bindExpr(n.Items[i].Name, n.Items[i].Expr)
		}
	case *ir.Selection, *ir.Sort, *ir.Top, *ir.Limit, *ir.Skip, *ir.Distinct, *ir.Eager, *ir.EntityCheck,
		*ir.Apply, *ir.CorrelatedApply, *ir.OptionalApply, *ir.SemiApply, *ir.AntiSemiApply,
		*ir.Argument, *ir.ProduceResults, *ir.Foreach,
		*ir.SetProperty, *ir.SetAllProperties, *ir.SetLabels, *ir.RemoveProperty, *ir.RemoveLabels,
		*ir.DeleteNode, *ir.DeleteRelationship, *ir.DetachDelete:
		// These bind no name of their own.
	default:
		for _, v := range p.Vars() {
			w.bindOther(v)
		}
	}
	for _, c := range p.Children() {
		w.walk(c)
	}
}

// bindsNodeOfDelete reports whether name is in b.deleteNodeVars. A nil receiver
// reports false.
func (b *buildOpts) bindsNodeOfDelete(name string) bool {
	if b == nil || b.deleteNodeVars == nil {
		return false
	}
	_, ok := b.deleteNodeVars[name]
	return ok
}

// deletedNodeValue returns v, or the deleted node v names when v is a node id the
// upgrade could not resolve. The caller has established that v is a node.
func deletedNodeValue(v expr.Value) expr.Value {
	if iv, ok := v.(expr.IntegerValue); ok {
		return expr.NodeValue{ID: uint64(iv), Deleted: true}
	}
	return v
}
