package cypher

// lazy_node_list.go — lists of lazy nodes, materialised when observed
// (rmp #3339).
//
// # What it saves
//
// collect(c) built every node of its list whole — every property copied into a
// map, every label — although a statement often reads the list only through
// properties of its elements. Q032 of the Portal BASE catalogue reads
// `collect(DISTINCT c)` with `reduce(total = 0.0, x IN cs | total + x.price)`:
// 1.26 GiB allocated at N=1, 1.21 GiB of it in nodePropsToExprMap under the
// collect argument (q-fixes-prof/n1/allocs). rmp #3335 carries the list as ids
// when size() or UNWIND are its only readers; any other reader kept it whole.
//
// # The value
//
// On a read-only statement at a pinned snapshot ([buildOpts.pinnedRead]) the
// argument of collect(n), n a plain node binding, is a DETACHED
// [expr.LazyNodeValue]: the node id plus a [listNodeResolver] over the
// statement's read view, which answers a property or label read on its own and
// builds the whole node on request ([expr.NodeMaterializer]). A list rmp #3335
// carries as ids keeps that form.
//
// # Where it is observed
//
// A detached lazy node answers, without being built:
//
//   - n.k, n[k], n:L (the evaluator's lazy branches, through the resolver);
//   - =, <>, IN, DISTINCT, grouping and hashing (by id, as a node compares);
//   - ORDER BY, min and max ([expr.Compare] orders a node by id);
//   - IS NULL (a lazy node is not null).
//
// Every other observation receives the whole node, built through the same
// [upgradeNodeIDToValue] collect(n) used, at the same snapshot:
//
//   - a function argument ([expr.ResolveLazyNodes]; the structural list
//     functions size, head, last, tail and reverse take their list as it is);
//   - a map projection;
//   - a row cell: [evalRow] never returns a bare detached lazy node, so a WITH
//     or RETURN item, a grouping or sort key, a pattern endpoint and every
//     operator that reads a cell see a whole node; UNWIND resolves each element
//     ([resolveLazyElements]);
//   - a procedure argument ([resolveProcArgs]);
//   - the result: [Result.materialize] and a streamed Result's Next resolve
//     every cell, at any depth, while the snapshot is held, so no lazy value
//     leaves the statement.
//
// Lists, maps and the lazy nodes inside them may otherwise pass through WITH,
// subqueries (whose seed keeps a lazy node's id), aggregation and sorting
// unchanged.
//
// # Why the answers are unchanged
//
// The statement writes nothing and reads one snapshot, so a node built when it
// is observed equals the node collect(n) would have built. A writing statement
// never sets pinnedRead and builds whole nodes as before.
//
// # Concurrency
//
// A detached lazy node is immutable after construction, never reset and never
// drawn from a pooled arena. Its resolver holds only the read view, whose reads
// are safe for concurrent use, so a list may be shared by the parallel
// aggregation workers and the operators that read it.

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// listNodeResolver is the [expr.DetachedNodeResolver] of the lazy nodes a
// collect(n) list holds: [lazyNodeResolver] for single reads, and the whole node
// as [upgradeNodeIDToValue] builds it. Safe for concurrent use.
type listNodeResolver struct {
	g *lpg.ReadView[string, float64]
}

// NodeProperty implements [expr.NodeResolver].
func (r listNodeResolver) NodeProperty(id uint64, key string) (expr.Value, bool) {
	return lazyNodeResolver(r).NodeProperty(id, key)
}

// NodeDateProperty implements the evaluator's unboxed Date read, as
// [lazyNodeResolver.NodeDateProperty] does.
func (r listNodeResolver) NodeDateProperty(id uint64, key string) (days int64, isDate, present bool) {
	return lazyNodeResolver(r).NodeDateProperty(id, key)
}

// HasNodeLabel implements [expr.NodeResolver].
func (r listNodeResolver) HasNodeLabel(id uint64, label string) bool {
	return lazyNodeResolver(r).HasNodeLabel(id, label)
}

// MaterializeNode implements [expr.NodeMaterializer] with the build collect(n)
// performed before rmp #3339.
func (r listNodeResolver) MaterializeNode(id uint64) (expr.NodeValue, bool) {
	nv, ok := upgradeNodeIDToValue(expr.IntegerValue(int64(id)), r.g).(expr.NodeValue)
	return nv, ok
}

// pagedListNodeResolver is [listNodeResolver] on the paged engine (task 3456):
// single reads through [pagedNodeResolver], the whole node as
// [pagedUpgradeNodeID] builds it, all at the statement's snapshot. Safe for
// concurrent use.
type pagedListNodeResolver struct {
	pagedNodeResolver
}

// MaterializeNode implements [expr.NodeMaterializer].
func (r pagedListNodeResolver) MaterializeNode(id uint64) (expr.NodeValue, bool) {
	nv, ok := pagedUpgradeNodeID(r.ps, expr.IntegerValue(int64(id))).(expr.NodeValue)
	return nv, ok
}

// newLazyCollectArgEval returns the pre-projection evaluator of the argument of
// agg when agg is collect(n), n a plain node binding, on a read-only statement
// at a pinned snapshot, and nil otherwise. The evaluator returns a detached lazy
// node where [newAggregationEval] built the node whole, and every other value
// — null, a node an upstream operator already built, an integer that names no
// node — as that path returns it.
func newLazyCollectArgEval(
	agg *ir.AggregateExpr,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) func(exec.Row) (expr.Value, error) {
	if g == nil || bopts == nil || !bopts.pinnedRead || bopts.lazyNodeListsDisabled {
		return nil
	}
	v, isVar := agg.ArgumentExpr.(*ast.Variable)
	if !isVar || !strings.EqualFold(agg.Function, "collect") {
		return nil
	}
	col, ok := schemaSnap[v.Name]
	if !ok {
		return nil
	}
	bv, _ := resolveBoundVar(schemaBinding{name: v.Name, col: col}, bopts, nil)
	if bv.kind&(bindEntityKinds|bindScalarPassThrough) != 0 || bopts.aliasHasScalarFact(v.Name) {
		return nil
	}
	ref, _ := newAggregationNodeRefEval(v, schemaSnap, g, params, reg, bopts)
	if ps := pagedOf(g); ps != nil {
		res := pagedListNodeResolver{pagedNodeResolver{ps: ps}}
		return func(row exec.Row) (expr.Value, error) {
			cell, err := ref(row)
			if err != nil {
				return nil, err
			}
			iv, isID := cell.(expr.IntegerValue)
			if !isID || iv < 0 || !pagedNodeExists(ps, graph.NodeID(iv)) {
				// The identity gate of upgradeNodeIDToValue: a value that names no
				// node is collected as it is.
				return cell, nil
			}
			return expr.NewDetachedLazyNodeValue(uint64(iv), res), nil
		}
	}
	var res expr.DetachedNodeResolver = listNodeResolver{g: g}
	mapper := g.AdjList().Mapper()
	return func(row exec.Row) (expr.Value, error) {
		cell, err := ref(row)
		if err != nil {
			return nil, err
		}
		iv, isID := cell.(expr.IntegerValue)
		if !isID || !mapper.Exists(graph.NodeID(iv)) {
			// The identity gate of upgradeNodeIDToValue: a value that names no
			// node is collected as it is.
			return cell, nil
		}
		return expr.NewDetachedLazyNodeValue(uint64(iv), res), nil
	}
}

// resolveLazyElements returns lv with every detached lazy node it holds as an
// element replaced by the node it stands for; lv itself when it holds none.
// Nested lists and maps are left as they are: an element that is a list does
// not become a node cell.
func resolveLazyElements(lv expr.ListValue) expr.ListValue {
	var out expr.ListValue
	for i, e := range lv {
		lz, ok := e.(*expr.LazyNodeValue)
		if !ok {
			if out != nil {
				out[i] = e
			}
			continue
		}
		nv, built := lz.Materialize()
		if !built {
			if out != nil {
				out[i] = e
			}
			continue
		}
		if out == nil {
			out = make(expr.ListValue, len(lv))
			copy(out, lv[:i])
		}
		out[i] = nv
	}
	if out == nil {
		return lv
	}
	return out
}

// resolveProcArgs wraps every argument evaluator of a procedure call so the
// procedure receives no detached lazy node, at any depth.
func resolveProcArgs(argEvals []func(exec.Row) (expr.Value, error)) {
	for i, eval := range argEvals {
		argEvals[i] = func(row exec.Row) (expr.Value, error) {
			v, err := eval(row)
			if err != nil {
				return nil, err
			}
			return expr.ResolveLazyNodes(v), nil
		}
	}
}

// resolveLazyCells replaces, in place, every cell of row that holds a detached
// lazy node by the value [expr.ResolveLazyNodes] makes of it.
func resolveLazyCells(row []expr.Value) {
	for i, v := range row {
		switch v.(type) {
		case *expr.LazyNodeValue, expr.ListValue, expr.MapValue:
			row[i] = expr.ResolveLazyNodes(v)
		}
	}
}
