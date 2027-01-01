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
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
)

// nodeVarsOfDelete returns the variables of plan that can bind a node when plan deletes,
// and nil when it does not. A name may have another binding too, which holds no node:
// the facts of the scope that reads it tell ([buildOpts.bindsNodeOfDelete]).
func nodeVarsOfDelete(plan ir.LogicalPlan) map[string]struct{} {
	if !ir.ContainsDelete(plan) {
		return nil
	}
	return nodeVarsOf(plan)
}

// nodeVarsOf returns the variables of plan that can bind a node.
func nodeVarsOf(plan ir.LogicalPlan) map[string]struct{} {
	w := nodeVarWalk{node: map[string]struct{}{}, alias: map[string][]string{}}
	w.walk(plan)
	// An alias can be a node when a variable it renames can.
	for changed := true; changed; {
		changed = false
		for name, sources := range w.alias {
			if _, ok := w.node[name]; ok {
				continue
			}
			if slices.ContainsFunc(sources, func(src string) bool { _, ok := w.node[src]; return ok }) {
				w.node[name] = struct{}{}
				changed = true
			}
		}
	}
	return w.node
}

// nodeVarWalk collects how a plan binds each name: as a node, or as a renaming of other
// names.
type nodeVarWalk struct {
	node  map[string]struct{}
	alias map[string][]string
}

func (w *nodeVarWalk) walk(p ir.LogicalPlan) {
	if p == nil {
		return
	}
	switch n := p.(type) {
	case *ir.Projection:
		for i := range n.Items {
			w.rename(n.Items[i].Name, n.Items[i].Expr)
		}
	case *ir.EagerAggregation:
		for i, e := range n.GroupByExprs {
			if i < len(n.GroupBy) {
				w.rename(n.GroupBy[i], e)
			}
		}
	default:
		names, _ := nodeVarsBoundBy(p)
		for _, name := range names {
			w.node[name] = struct{}{}
		}
	}
	for _, c := range p.Children() {
		w.walk(c)
	}
}

// rename records that name is the variable e, when e is one.
func (w *nodeVarWalk) rename(name string, e ast.Expression) {
	if v, ok := e.(*ast.Variable); ok && v.Name != name {
		w.alias[name] = append(w.alias[name], v.Name)
	}
}

// nodeVarsBoundBy returns the variables that the operator p itself binds to nodes, and
// whether p is an operator this function knows. Every operator of cypher/ir stands in
// one of the cases, which TestNodeBindingCoversEveryOperator_3914 checks: one left out
// made a deleted node a number, with no error (rmp #3910, #3914). For an operator it
// does not know it returns every variable, as the facts of the scope have the last word
// ([buildOpts.bindsNodeOfDelete]).
func nodeVarsBoundBy(p ir.LogicalPlan) (names []string, known bool) { // one case per operator
	switch n := p.(type) {
	case *ir.AllNodesScan:
		return []string{n.NodeVar}, true
	case *ir.NodeByLabelScan:
		return []string{n.NodeVar}, true
	case *ir.NodeByIndexSeek:
		return []string{n.NodeVar}, true
	case *ir.NodeByIndexRangeScan:
		return []string{n.NodeVar}, true
	case *ir.Expand:
		return []string{n.ToVar}, true
	case *ir.OptionalExpand:
		return []string{n.ToVar}, true
	case *ir.VarLengthExpand:
		if n.BindsFrom {
			return []string{n.FromVar, n.ToVar}, true
		}
		return []string{n.ToVar}, true
	case *ir.ProjectEndpoints:
		return []string{n.StartVar, n.EndVar}, true
	case *ir.CreateNode:
		return []string{n.NodeVar}, true
	case *ir.Merge:
		return n.BoundVars, true // the pattern of a Merge is one node
	case *ir.MergePattern:
		for i := range n.Nodes {
			if !n.Nodes[i].Bound {
				names = append(names, n.Nodes[i].Var)
			}
		}
		return names, true

	// These rename variables, which the walk follows.
	case *ir.Projection, *ir.EagerAggregation:
		return nil, true

	// These bind relationships, paths, lists or other values, never a node by its id:
	// a node in the element of an UNWIND, a column of a CALL or a YIELD is a value.
	case *ir.CreateRelationship, *ir.MergeRelationship, *ir.ShortestPath, *ir.NamedPath,
		*ir.Unwind, *ir.RollUpApply, *ir.ProcedureCall, *ir.ShowIndexes, *ir.ShowConstraints:
		return nil, true

	// The variables of these are those of their children: the columns of a CALL are the
	// columns of its body, which have the same names.
	case *ir.Apply, *ir.CorrelatedApply, *ir.OptionalApply, *ir.SemiApply, *ir.AntiSemiApply,
		*ir.CallSubquery, *ir.Foreach, *ir.MergeActions, *ir.SubqueryExists, *ir.SubqueryCount, *ir.Union, *ir.UnionAll,
		*ir.Argument, *ir.ProduceResults, *ir.Selection, *ir.Sort, *ir.Top, *ir.Limit, *ir.Skip, *ir.Distinct,
		*ir.Eager, *ir.EntityCheck,
		*ir.SetProperty, *ir.SetAllProperties, *ir.SetLabels, *ir.RemoveProperty, *ir.RemoveLabels,
		*ir.DeleteNode, *ir.DeleteRelationship, *ir.DetachDelete,
		*ir.CreateIndex, *ir.DropIndex, *ir.CreateConstraint, *ir.DropConstraint:
		return nil, true
	}
	return p.Vars(), false
}

// bindsNodeOfDelete reports whether the variable name of the scope being built holds a
// node by its id in a statement that deletes: b.deleteNodeVars has it, and no fact of the
// scope says that its column holds something else. The name may be that of a node in one
// scope and of the element of a FOREACH in another (rmp #3910). A nil receiver reports
// false.
func (b *buildOpts) bindsNodeOfDelete(name string) bool {
	if b == nil || b.deleteNodeVars == nil {
		return false
	}
	if _, ok := b.deleteNodeVars[name]; !ok || b.aliasHasScalarFact(name) {
		return false
	}
	_, chain := b.pathVarChain[name]
	_, path := b.pathVarMeta[name]
	_, rels := b.vleRelMeta[name]
	_, edge := b.edgeVarMeta[name]
	return !chain && !path && !rels && !edge
}

// deletedNodeValue returns v, or the deleted node v names when v is a node id the
// upgrade could not resolve. The caller has established that v is a node.
func deletedNodeValue(v expr.Value) expr.Value {
	if iv, ok := v.(expr.IntegerValue); ok {
		return expr.NodeValue{ID: uint64(iv), Deleted: true}
	}
	return v
}

// tryBuildBoundNode builds the Selection p when it tests a node bound before the clause that an
// earlier clause may have deleted ([ir.Selection.BoundNode]): it drops the rows on which the
// node is null or gone. The plan has the test only where it cannot see what a later clause
// deletes, so nothing else in this package may ask it for another operator (rmp #4139).
func tryBuildBoundNode(
	p *ir.Selection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	lw, ok := walker.(*lpgNodeWalker)
	if p.BoundNode == "" || !ok || lw.g == nil {
		return nil, false, nil
	}
	ps := pagedOf(lw.g)
	child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	col, ok := schema[p.BoundNode]
	if !ok {
		return nil, false, fmt.Errorf("cypher: no column holds the node %q", p.BoundNode)
	}
	return exec.NewFilter(child, func(row exec.Row) (expr.Value, error) {
		if col >= len(row) || expr.IsNull(row[col]) {
			return expr.BoolValue(false), nil
		}
		id, ok := nodeIDOrNodeValue(row[col])
		return expr.BoolValue(!ok || pagedNodeExists(ps, graph.NodeID(id))), nil
	}), true, nil
}
