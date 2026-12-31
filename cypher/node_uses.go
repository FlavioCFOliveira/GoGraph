package cypher

// node_uses.go — the variables of a plan whose node an expression reads (rmp #4144). The answer
// decides only what a scan hands on and how many nodes a build keeps, never a value: a name
// that is missing costs a second read, one too many a copy.

import (
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
)

// nodeUsesKey is the key of the uses of a plan in the memo of its cache entry.
type nodeUsesKey struct{}

// nodeUses are the names whose properties or labels an expression of a plan reads, and the
// number of nodes worth keeping for them. Read-only once it is made, but for cells.
type nodeUses struct {
	read map[string]struct{}
	// sought are those that something reads besides the first filter over the scan of the
	// variable. A seek of an equality takes the place of the scan and of that filter.
	sought map[string]struct{}
	// places counts no variable that only the filters over its own scan read, which are done
	// with a node before any other operator sees it, and none that only a label test reads,
	// which keeps no node.
	places int
	// keys are the names of the properties that the expressions read of these variables, at most
	// readseam.MaxPropCells, and cells their table with what the executions add to it, which is
	// the one part that changes (node_cells.go).
	keys  []string
	cells atomic.Pointer[cellTable]
}

// noNodeUses stands for the uses of a plan that is not known. Its table is not used.
var noNodeUses = &nodeUses{places: someKeptNodes}

// nodeUses returns the uses of the cached plan being built. The plan is walked once for each
// cache entry. A build of anything else, a subquery for example, knows none.
func (b *buildOpts) nodeUses() *nodeUses {
	if b.writeUses != nil {
		return b.writeUses
	}
	if b.unreadRelRoot == nil || b.scalarUseMemo == nil {
		return noNodeUses
	}
	return b.scalarUseMemo.nodeUses(b.unreadRelRoot)
}

// nodeUses returns the uses of plan, the plan of the cache entry that m belongs to.
func (m *nodeScalarUseMemo) nodeUses(plan ir.LogicalPlan) *nodeUses {
	v, ok := m.refs.Load(nodeUsesKey{})
	if !ok {
		v, _ = m.refs.LoadOrStore(nodeUsesKey{}, nodeUsesOf(plan))
	}
	u, _ := v.(*nodeUses)
	return u
}

// keepsNodes reports whether the build keeps nodes: that of a statement that reads at a pinned
// snapshot, and that of a cached statement that writes (rmp #4231).
func (b *buildOpts) keepsNodes() bool {
	return (b.pinnedRead || b.writeUses != nil) && !b.keptNodesDisabled
}

// keptPlaces returns the number of nodes the build keeps, 0 for one that may keep none.
func (b *buildOpts) keptPlaces() int {
	if !b.keepsNodes() {
		return 0
	}
	return b.nodeUses().places
}

// nodeUsesOf walks plan.
func nodeUsesOf(plan ir.LogicalPlan) *nodeUses {
	w := nodeUseWalk{
		read: map[string]struct{}{}, alias: map[string][]string{}, bound: map[string]struct{}{},
		first: map[string]struct{}{}, later: map[string]struct{}{}, labelled: map[string]struct{}{}, carriers: collectNodeIDCarriers(plan),
		props: new([]readProp),
	}
	w.plan(plan)
	u := &nodeUses{}
	todo := make([]string, 0, len(w.read))
	for name := range w.read {
		todo = append(todo, name)
	}
	// What reads a name reads the variables that it renames.
	for len(todo) > 0 {
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if _, ok := w.bound[name]; ok {
			u.places++
		}
		for _, src := range w.alias[name] {
			if _, ok := w.read[src]; !ok {
				w.read[src] = struct{}{}
				todo = append(todo, src)
			}
		}
	}
	u.places = max(1, min(u.places, maxKeptNodes))
	u.sought = w.read
	maps.Copy(u.sought, w.later)
	maps.Copy(u.sought, w.labelled)
	u.read = maps.Clone(u.sought)
	maps.Copy(u.read, w.first)
	for _, p := range *w.props {
		_, node := w.bound[p.of]
		if _, renamed := w.alias[p.of]; (node || renamed) && len(u.keys) < readseam.MaxPropCells && !slices.Contains(u.keys, p.key) {
			u.keys = append(u.keys, p.key)
		}
	}
	u.cells.Store(unaskedCells(u.keys))
	return u
}

// readProp is a property of a variable that an expression names.
type readProp struct{ of, key string }

// scannedBelow returns the variable of the scan that p, a stack of filters, stands on.
func scannedBelow(p ir.LogicalPlan) string {
	for {
		switch n := p.(type) {
		case *ir.Selection:
			p = n.Child
		case *ir.AllNodesScan:
			return n.NodeVar
		case *ir.NodeByLabelScan:
			return n.NodeVar
		default:
			return ""
		}
	}
}

// nodeUseWalk collects the uses of a plan. It looks at the expressions of the reading clauses
// only: what an updating clause reads of a node it reads after the writes of the row before,
// and a kept node does not outlive a write.
type nodeUseWalk struct {
	read  map[string]struct{}
	alias map[string][]string // a name, and the variables that it renames
	bound map[string]struct{} // by a scan, a seek or an expansion
	// first are read by the filter next to their own scan, later by another one over it.
	first, later map[string]struct{}
	// labelled are read by a label test.
	labelled map[string]struct{}
	carriers []ir.LogicalPlan // the operators that pass a node on as its id
	props    *[]readProp      // in the order of the walk, not each once
}

func (w *nodeUseWalk) plan(p ir.LogicalPlan) {
	switch n := p.(type) {
	case nil:
		return
	case *ir.AllNodesScan:
		w.bound[n.NodeVar] = struct{}{}
	case *ir.NodeByLabelScan:
		w.bound[n.NodeVar] = struct{}{}
	case *ir.NodeByIndexSeek:
		w.bound[n.NodeVar] = struct{}{}
	case *ir.NodeByIndexRangeScan:
		w.bound[n.NodeVar] = struct{}{}
	case *ir.Expand:
		w.bound[n.ToVar] = struct{}{}
	case *ir.OptionalExpand:
		w.bound[n.ToVar] = struct{}{}
	case *ir.VarLengthExpand:
		w.bound[n.ToVar] = struct{}{}
	case *ir.Selection:
		if name := scannedBelow(n); name != "" {
			own := nodeUseWalk{read: map[string]struct{}{}, props: w.props}
			own.labelled = own.read
			own.expr(n.PredicateExpr)
			if _, ok := own.read[name]; ok && len(own.read) == 1 {
				if _, more := n.Child.(*ir.Selection); more {
					w.later[name] = struct{}{}
				} else {
					w.first[name] = struct{}{}
				}
				break
			}
		}
		w.expr(n.PredicateExpr)
	case *ir.Projection:
		for i := range n.Items {
			w.item(n, n.Items[i].Name, n.Items[i].Expr)
		}
	case *ir.EagerAggregation:
		for i, e := range n.GroupByExprs {
			if i < len(n.GroupBy) {
				w.item(n, n.GroupBy[i], e)
			}
		}
		for i := range n.Aggregates {
			a := &n.Aggregates[i]
			if _, bare := a.ArgumentExpr.(*ast.Variable); bare && strings.EqualFold(a.Function, "count") {
				continue // counts bindings, by identity
			}
			w.expr(a.ArgumentExpr)
		}
	case *ir.Sort:
		for i := range n.SortItems {
			w.expr(n.SortItems[i].Expr)
		}
	case *ir.Top:
		for i := range n.SortItems {
			w.expr(n.SortItems[i].Expr)
		}
	case *ir.Unwind:
		w.expr(n.ListExpr)
	}
	for _, c := range p.Children() {
		w.plan(c)
	}
}

// item records the output e of p under the name: a bare variable is passed on by a carrier
// and read whole by any other operator.
func (w *nodeUseWalk) item(p ir.LogicalPlan, name string, e ast.Expression) {
	v, bare := e.(*ast.Variable)
	if !bare {
		w.expr(e)
		return
	}
	for _, c := range w.carriers {
		if c == p {
			if v.Name != name {
				w.alias[name] = append(w.alias[name], v.Name)
			}
			return
		}
	}
	w.read[v.Name] = struct{}{}
}

// expr records the variables that e reads; id(n) reads no more than the row holds.
func (w *nodeUseWalk) expr(e ast.Expression) {
	if e == nil {
		return
	}
	var ident ast.Node // the variable of an id() or a label test just seen, which Walk yields later
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.FunctionInvocation:
			if len(x.Args) == 1 && (x.Builtin() == "id" || x.Builtin() == "elementid") {
				if v, ok := x.Args[0].(*ast.Variable); ok {
					ident = v
				}
			}
		case *ast.Property:
			if v, ok := x.Receiver.(*ast.Variable); ok {
				*w.props = append(*w.props, readProp{v.Name, x.Key})
			}
		case *ast.LabelPredicate:
			if v, ok := x.Receiver.(*ast.Variable); ok {
				ident = v
				w.labelled[v.Name] = struct{}{}
			}
		case *ast.Variable:
			if ast.Node(x) != ident {
				w.read[x.Name] = struct{}{}
			}
		}
	}
}
