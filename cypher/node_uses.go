package cypher

// node_uses.go — the variables of a plan whose node an expression reads (rmp #4144). The answer
// decides only what a scan hands on and how many nodes a build keeps, never a value: a name
// that is missing costs a second read, one too many a copy.

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// nodeUsesKey is the key of the uses of a plan in the memo of its cache entry.
type nodeUsesKey struct{}

// nodeUses are the names whose properties or labels an expression of a plan reads, and the
// number of nodes worth keeping for them. Read-only once it is made.
type nodeUses struct {
	read   map[string]struct{}
	places int
}

var noNodeUses = &nodeUses{places: someKeptNodes}

// nodeUses returns the uses of the cached plan being built. The plan is walked once for each
// cache entry. A build of anything else, a subquery for example, knows none.
func (b *buildOpts) nodeUses() *nodeUses {
	if b.unreadRelRoot == nil || b.scalarUseMemo == nil {
		return noNodeUses
	}
	v, ok := b.scalarUseMemo.refs.Load(nodeUsesKey{})
	if !ok {
		v, _ = b.scalarUseMemo.refs.LoadOrStore(nodeUsesKey{}, nodeUsesOf(b.unreadRelRoot))
	}
	u, _ := v.(*nodeUses)
	return u
}

// keptPlaces returns the number of nodes the build keeps, 0 for one that may keep none.
func (b *buildOpts) keptPlaces() int {
	if !b.pinnedRead || b.keptNodesDisabled {
		return 0
	}
	return b.nodeUses().places
}

// nodeUsesOf walks plan.
func nodeUsesOf(plan ir.LogicalPlan) *nodeUses {
	w := nodeUseWalk{
		read: map[string]struct{}{}, alias: map[string][]string{}, bound: map[string]struct{}{},
		carriers: collectNodeIDCarriers(plan),
	}
	w.plan(plan)
	u := &nodeUses{read: w.read}
	todo := make([]string, 0, len(w.read))
	for name := range w.read {
		if _, ok := w.bound[name]; ok {
			u.places++
		}
		todo = append(todo, name)
	}
	// What reads a name reads the variables that it renames.
	for len(todo) > 0 {
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, src := range w.alias[name] {
			if _, ok := w.read[src]; ok {
				continue
			}
			w.read[src] = struct{}{}
			todo = append(todo, src)
			if _, ok := w.bound[src]; ok {
				u.places++
			}
		}
	}
	u.places = max(1, min(u.places, maxKeptNodes))
	return u
}

// nodeUseWalk collects the uses of a plan.
type nodeUseWalk struct {
	read     map[string]struct{}
	alias    map[string][]string // a name, and the variables that it renames
	bound    map[string]struct{} // by a scan, a seek or an expansion
	carriers []ir.LogicalPlan    // the operators that pass a node on as its id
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
	var ident ast.Node // the variable of an id() just seen, which Walk yields later
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.FunctionInvocation:
			if len(x.Args) == 1 && (x.Builtin() == "id" || x.Builtin() == "elementid") {
				if v, ok := x.Args[0].(*ast.Variable); ok {
					ident = v
				}
			}
		case *ast.Variable:
			if ast.Node(x) != ident {
				w.read[x.Name] = struct{}{}
			}
		}
	}
}
