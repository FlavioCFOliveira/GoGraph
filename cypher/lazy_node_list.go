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
// 1.26 GiB allocated at N=1, 1.21 GiB of it building property maps under the
// collect argument (q-fixes-prof/n1/allocs). rmp #3335 carries the list as ids
// when size() or UNWIND are its only readers; any other reader kept it whole.
//
// # The value
//
// On a read-only statement at a pinned snapshot ([buildOpts.pinnedRead]) the
// argument of collect(n), n a plain node binding, is a DETACHED
// [expr.LazyNodeValue]: the node id plus a [pagedListNodeResolver] over the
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
//     as it makes its row ([resolveLazyElement]);
//   - a procedure argument ([buildProcedureCallOperator]);
//   - the result: [Result.materialize] and a streamed Result's Next resolve
//     every cell, at any depth, while the snapshot is held, so no lazy value
//     leaves the statement. Both charge the nodes while they build them.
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
// drawn from a pooled arena. Its resolver holds the read view and the node reads of the
// build ([nodeReads]), which are safe for concurrent use, so a list may be shared by the parallel
// aggregation workers and the operators that read it.

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// pagedListNodeResolver answers the reads of a lazy node of a list (task 3456):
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
	ps := pagedOf(g)
	reads := nodeReadsOf(bopts, g)
	bound := reads.bindsNode(v.Name)
	var res expr.DetachedNodeResolver = pagedListNodeResolver{pagedNodeResolver{ps: ps, reads: reads}}
	return func(row exec.Row) (expr.Value, error) {
		cell, err := ref(row)
		if err != nil {
			return nil, err
		}
		iv, isID := cell.(expr.IntegerValue)
		if !isID || iv < 0 || !bound && !reads.reader(ps).checkNode(uint64(iv)) {
			// The identity gate of upgradeNodeIDToValue: a value that names no
			// node is collected as it is.
			return cell, nil
		}
		return expr.NewDetachedLazyNodeValue(uint64(iv), res), nil
	}
}

// resolveLazyElement returns the node that the element e of an unwound list stands for, and
// any other element as it is: one that is a list or a map does not become a node cell. The
// elements are built one at a time, as their rows are made: the list can stand for far more
// than it holds (rmp #4123).
func resolveLazyElement(e expr.Value) (expr.Value, error) {
	if lz, ok := e.(*expr.LazyNodeValue); ok {
		if nv, built := lz.Materialize(); built {
			return nv, nil
		}
	}
	return e, nil
}

// holdsLazy reports whether v is of a kind that is or holds a detached lazy node.
func holdsLazy(v expr.Value) bool {
	switch v.(type) {
	case *expr.LazyNodeValue, expr.ListValue, expr.MapValue:
		return true
	}
	return false
}

// rowNodes builds the nodes in the rows of a kept result, and charges them while it does
// (rmp #4123): the lists of a row can stand for far more than any limit.
type rowNodes struct {
	expr.NodeBuilder
	r      *Result
	before int64 // bytes of the rows before, for the byte cap
	built  int64 // bytes built for this row, charged already
}

func newRowNodes(r *Result) *rowNodes {
	n := &rowNodes{r: r}
	n.Hold = n.hold
	return n
}

func (n *rowNodes) hold(_ expr.Value, bytes int64) error {
	n.built += bytes
	if n.r.maxBytes > 0 && n.before+n.built > n.r.maxBytes {
		return ErrResultBytesExceeded
	}
	if n.r.charged() {
		return n.r.charge(bytes)
	}
	return nil
}

// streamedNodes builds the nodes in the row in hand of a streamed result. They count for the
// statement until the next row, and for the byte cap with their size as data, as the row does.
type streamedNodes struct {
	expr.NodeBuilder
	mem   listMemory
	given int64         // size as data of the rows before
	size  int64         // of the nodes built for this row
	max   int64         // 0: no cap
	ahead *streamChunks // the rows read ahead, whose memory the nodes may need; nil for none
}

func (n *streamedNodes) hold(node expr.Value, bytes int64) error {
	if nv, ok := node.(expr.NodeValue); ok {
		if n.size += streamedNodeSize(&nv); n.max > 0 && n.given+n.size > n.max {
			return ErrResultBytesExceeded
		}
	}
	if n.ahead != nil && n.ahead.mem.local.Used() > 0 {
		if n.mem.tryGrow(bytes) {
			return nil
		}
		n.ahead.giveBack() // the row in hand comes before the rows after it
	}
	return n.mem.grow(bytes)
}

// resolveRowNodes replaces, in place, every cell of the current row of a streamed result that
// holds a detached lazy node by the value [expr.ResolveLazyNodes] makes of it.
func (r *Result) resolveRowNodes() error {
	n := r.life.nodes
	if n != nil {
		n.mem.reset() // the row before is gone
		n.given, n.size = r.life.bytes, 0
	}
	row := r.curRow()
	for i, v := range row {
		if !holdsLazy(v) {
			continue
		}
		if n == nil {
			n = &streamedNodes{mem: listMemory{ctx: r.life.ctx, open: r.life.open}, given: r.life.bytes, max: r.maxBytes, ahead: r.life.chunks}
			n.Hold = n.hold
			r.life.nodes = n
		}
		nv, err := n.Resolve(v)
		if err != nil {
			return err
		}
		row[i] = nv
	}
	return nil
}
