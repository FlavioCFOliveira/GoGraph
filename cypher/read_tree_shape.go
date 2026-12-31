package cypher

// read_tree_shape.go — which statements keep their operator trees ([newTreePlan]), by the nodes
// of the plan and the expressions in it (rmp #4194, #4212; docs/design-plan-reuse.md section 6).
//
// The lists are closed. A node, an operator of an expression or a function that is on none of
// them is not admitted, so a new one is refused until somebody has judged what it keeps from
// one execution to the next.

import (
	"context"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// newTreePlan returns how the trees of entry are kept, or nil when they are not. The plan is,
// from the root down,
//
//	RETURN, with an ORDER BY, a SKIP and a LIMIT or without
//	0 or 1 aggregation
//	0 or 1 UNWIND
//	0 to 8 expansions, filters and OPTIONAL MATCH
//	a single row, or a seek
//
// where the seek is one equality of a property with a constant, each filter a condition in the
// grammar of [treeCondition], each item what [treeScope.item] admits, and every other expression
// one of [treeScope.scalar].
func newTreePlan(entry *planCacheEntry) *treePlan {
	if entry.containsWrite || entry.inTx != nil || entry.planMode != parser.PlanModeNone ||
		len(entry.hints)+len(entry.hintJoins) != 0 || entry.hintErr != nil || entry.semaErr != nil ||
		len(entry.reorderCandidates) != 0 || len(entry.anchorSwapCandidates) != 0 {
		return nil
	}
	pr, ok := entry.plan.(*ir.ProduceResults)
	if !ok {
		return nil
	}
	tp := &treePlan{}
	at, sorts, ok := tp.tail(pr.Child)
	if !ok {
		return nil
	}
	proj, ok := at.(*ir.Projection)
	if !ok || len(proj.Items) == 0 || len(proj.Items) > treeMaxItems {
		return nil
	}
	at = proj.Child
	agg, _ := at.(*ir.EagerAggregation)
	if agg != nil {
		if at = agg.Child; at == nil || len(agg.GroupBy)+len(agg.Aggregates) > treeMaxItems {
			return nil
		}
	}
	below := treeScope{nodes: map[string]struct{}{}, scalars: map[string]struct{}{}}
	unwind, _ := at.(*ir.Unwind)
	if unwind != nil {
		at = unwind.Child
	}
	steps := treeSteps{tp: tp, nodes: below.nodes}
	if !steps.descend(at, nil) || !steps.settled() {
		return nil
	}
	if unwind != nil {
		if _, taken := below.nodes[unwind.ElementVar]; taken || unwind.ElementVar == "" || !below.scalar(unwind.ListExpr) {
			return nil
		}
		below.scalars[unwind.ElementVar] = struct{}{}
		tp.reads(unwind.ListExpr)
	}
	in := below // what the items read
	if agg != nil {
		if in, ok = tp.aggregation(agg, below); !ok {
			return nil
		}
	}
	out := treeScope{nodes: map[string]struct{}{}, scalars: map[string]struct{}{}}
	for i := range proj.Items {
		it := &proj.Items[i]
		if !in.item(it.Expr) {
			return nil
		}
		tp.reads(it.Expr)
		if in.node(it.Expr) {
			out.nodes[it.Name] = struct{}{}
		} else {
			out.scalars[it.Name] = struct{}{}
		}
	}
	for _, k := range sorts {
		if !out.item(k.Expr) {
			return nil
		}
		tp.reads(k.Expr)
	}
	return tp
}

// tail records the LIMIT, the SKIP and the bound of the ORDER BY above the projection, and
// returns the plan below them with the keys of the ORDER BY. ok is false for a count that is
// neither a number in the text nor a parameter.
func (tp *treePlan) tail(at ir.LogicalPlan) (below ir.LogicalPlan, keys []ir.SortItem, ok bool) {
	count := func(e ast.Expression) bool {
		if e == nil {
			return true
		}
		_, isParam := e.(*ast.Parameter)
		tp.reads(e)
		return isParam
	}
	if l, is := at.(*ir.Limit); is {
		if tp.limit, at = l, l.Child; !count(l.CountExpr) || l.Count < 0 {
			return nil, nil, false
		}
	}
	if s, is := at.(*ir.Skip); is {
		if tp.skip, at = s, s.Child; !count(s.CountExpr) || s.Count < 0 {
			return nil, nil, false
		}
	}
	switch o := at.(type) {
	case *ir.Sort:
		return o.Child, o.SortItems, len(o.SortItems) != 0
	case *ir.Top:
		tp.top = o
		return o.Child, o.SortItems, count(o.OffsetExpr) && count(o.LimitExpr) && o.Limit >= 0 && o.Offset >= 0 && len(o.SortItems) != 0
	}
	return at, nil, true
}

// treeCounts are the rows that the LIMIT, the SKIP and the bound of an ORDER BY of one execution
// let through or leave out.
type treeCounts struct{ limit, skip, top int64 }

// countsFor returns the counts of an execution with params. ok is false for a value that is no
// count: the builder then says what is wrong with it.
func (tp *treePlan) countsFor(ctx context.Context, params map[string]expr.Value, reg expr.FunctionRegistry) (c treeCounts, ok bool) {
	ok = true
	count := func(e ast.Expression, n int64, kind string) int64 {
		if e != nil && ok {
			var err error
			n, err = resolveCountExpr(ctx, e, params, reg, kind)
			ok = err == nil
		}
		return n
	}
	if tp.top != nil {
		c.top = int64(topBoundRows(count(tp.top.OffsetExpr, tp.top.Offset, "SKIP"), count(tp.top.LimitExpr, tp.top.Limit, "LIMIT")))
	}
	if tp.skip != nil {
		c.skip = count(tp.skip.CountExpr, tp.skip.Count, "SKIP")
	}
	if tp.limit != nil {
		c.limit = count(tp.limit.CountExpr, tp.limit.Count, "LIMIT")
	}
	return c, ok
}

// treeSteps reads the part of a plan between the leaf and what is computed from its rows.
type treeSteps struct {
	tp      *treePlan
	nodes   map[string]struct{} // the variables that hold a node, or null after an OPTIONAL MATCH
	hops    []*ir.Expand
	filters []ast.Expression
	n       int
}

// descend takes the steps from at down to the leaf. optional is the OPTIONAL MATCH whose pattern
// they are, nil for the steps of the statement itself.
func (w *treeSteps) descend(at ir.LogicalPlan, optional *ir.OptionalApply) bool {
	for {
		switch p := at.(type) {
		case nil:
			return optional == nil && w.n == 0
		case *ir.Argument:
			return optional != nil && p.Tag == optional.ArgTag
		case *ir.OptionalApply:
			if optional != nil || !w.descend(p.Inner, p) {
				return false
			}
			at = p.Outer
		case *ir.Expand:
			if p.PathVar != "" || p.IntoVar != "" {
				return false
			}
			w.hops = append(w.hops, p)
			if p.ToVar != "" {
				w.nodes[p.ToVar] = struct{}{}
			}
			at = p.Child
		case *ir.Selection:
			if p.BoundNode != "" || p.InSearch || p.PredicateExpr == nil {
				return false
			}
			if scan, isScan := p.Child.(*ir.NodeByLabelScan); isScan {
				if optional != nil || !w.tp.seeks(p, scan) {
					return false
				}
				w.nodes[scan.NodeVar] = struct{}{}
				w.tp.reads(p.PredicateExpr)
				return true
			}
			w.filters = append(w.filters, p.PredicateExpr)
			at = p.Child
		default:
			return false
		}
		w.n++
		if w.n > treeMaxSteps {
			return false
		}
	}
}

// settled reports whether every hop starts at a node of the steps and every filter is a condition
// over them, and records what the filters read.
func (w *treeSteps) settled() bool {
	for _, h := range w.hops {
		if _, bound := w.nodes[h.FromVar]; !bound {
			return false
		}
	}
	for _, f := range w.filters {
		if !treeCondition(f, w.nodes) {
			return false
		}
		w.tp.reads(f)
	}
	return true
}

// aggregation admits agg over rows with the variables of below, and returns its columns.
//
// A grouping key that is a variable is refused: its evaluator keeps the node of the last row
// ([newAggregationNodeKeyEval]), which the next execution would take for its own. So is
// collect(n), whose list holds nodes that are read later, and the percentiles, whose second
// argument is a value of the build.
func (tp *treePlan) aggregation(agg *ir.EagerAggregation, below treeScope) (columns treeScope, ok bool) {
	columns.scalars = make(map[string]struct{}, len(agg.GroupBy)+len(agg.Aggregates))
	if len(agg.GroupByExprs) != len(agg.GroupBy) {
		return columns, false
	}
	for i, key := range agg.GroupByExprs {
		if _, isVar := key.(*ast.Variable); isVar || !below.scalar(key) {
			return columns, false
		}
		columns.scalars[agg.GroupBy[i]] = struct{}{}
		tp.reads(key)
	}
	for i := range agg.Aggregates {
		a := &agg.Aggregates[i]
		if a.SecondArgExpr != nil || a.ArgumentExpr == nil && a.Argument != "" {
			return columns, false
		}
		fn := strings.ToLower(a.Function)
		if !slices.Contains(treeAggregates, fn) || a.Argument == "" && fn != "count" {
			return columns, false
		}
		counted := fn == "count" && !a.Distinct && below.node(a.ArgumentExpr) // only null is looked for
		if a.Argument != "" && !counted && !below.scalar(a.ArgumentExpr) {
			return columns, false
		}
		columns.scalars[a.OutputName] = struct{}{}
		if a.ArgumentExpr != nil {
			tp.reads(a.ArgumentExpr)
		}
	}
	return columns, true
}

// treeAggregates are the aggregates whose state is made anew for each group.
var treeAggregates = []string{"count", "sum", "avg", "min", "max", "collect"}

// treeScope are the variables that an expression may read: those that hold a node, and the
// columns that hold any other value.
type treeScope struct{ nodes, scalars map[string]struct{} }

// node reports whether e is a variable that holds a node.
func (s treeScope) node(e ast.Expression) bool {
	v, ok := e.(*ast.Variable)
	if !ok {
		return false
	}
	_, ok = s.nodes[v.Name]
	return ok
}

// item reports whether e is a node of the row or what [treeScope.scalar] admits.
func (s treeScope) item(e ast.Expression) bool { return s.node(e) || s.scalar(e) }

// scalar reports whether e is computed from constants, columns and properties of nodes by the
// operators and functions listed here. Its evaluation keeps nothing but the resolved functions,
// which the registry of the tree drops ([nowAwareRegistry.forget]).
//
// Not admitted, among others: a regular expression, CASE, maps, comprehensions, patterns and
// subqueries, functions of time and of chance, and what the host's registry supplies.
func (s treeScope) scalar(e ast.Expression) bool {
	switch x := e.(type) {
	case *ast.Variable:
		_, ok := s.scalars[x.Name]
		return ok
	case *ast.Property:
		return treeProperty(x, s.nodes)
	case *ast.UnaryOp:
		switch x.Operator {
		case "-", "+", "NOT", "IS NULL", "IS NOT NULL":
			return s.scalar(x.Operand)
		}
		return false
	case *ast.BinaryOp:
		switch x.Operator {
		case "+", "-", "*", "/", "%", "^", "=", "<>", "<", "<=", ">", ">=", "AND", "OR", "XOR",
			"IN", startsWithOp, "ENDS WITH", "CONTAINS":
			return s.scalar(x.Left) && s.scalar(x.Right)
		}
		return false
	case *ast.ListLiteral:
		return s.every(x.Elements)
	case *ast.FunctionInvocation:
		return !x.Host && !x.Volatile && !x.Internal && !x.Quantifier && !x.Distinct && !x.CountStar && len(x.Namespace) == 0 &&
			slices.Contains(treeFunctions, strings.ToLower(x.Name)) && s.every(x.Args)
	}
	return treeConstant(e)
}

// every reports whether [treeScope.scalar] admits every one of es.
func (s treeScope) every(es []ast.Expression) bool {
	return !slices.ContainsFunc(es, func(e ast.Expression) bool { return !s.scalar(e) })
}

// treeFunctions are functions whose value depends on their arguments alone.
var treeFunctions = []string{
	"size", "head", "last", "tail", "coalesce",
	"tostring", "tointeger", "tofloat", "toboolean",
	"toupper", "tolower", "trim", "ltrim", "rtrim", "substring", "replace", "split", "left", "right", "reverse",
	"abs", "ceil", "floor", "round", "sign", "sqrt",
}

func treeConstant(e ast.Expression) bool {
	switch e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
		return true
	}
	return false
}

func treeProperty(e ast.Expression, nodes map[string]struct{}) bool {
	p, ok := e.(*ast.Property)
	if !ok || p.Key == "" {
		return false
	}
	v, ok := p.Receiver.(*ast.Variable)
	if !ok {
		return false
	}
	_, isNode := nodes[v.Name]
	return isNode
}

// treeCondition reports whether e is a test of labels, a comparison of a property with a
// constant or with a property, a test for a prefix or for an element of a list of constants, or
// an AND or OR of those. It is a part of the grammar of [parseTypedPredicate]: the part left
// out, a comparison with a date of the row, keeps a memo.
func treeCondition(e ast.Expression, nodes map[string]struct{}) bool {
	switch x := e.(type) {
	case *ast.LabelPredicate:
		v, ok := x.Receiver.(*ast.Variable)
		if !ok {
			return false
		}
		_, isNode := nodes[v.Name]
		return isNode
	case *ast.BinaryOp:
		switch x.Operator {
		case "AND", "OR":
			return treeCondition(x.Left, nodes) && treeCondition(x.Right, nodes)
		case "=", "<>", "<", "<=", ">", ">=":
			left, right := treeProperty(x.Left, nodes), treeProperty(x.Right, nodes)
			return left && (right || treeConstant(x.Right)) || right && treeConstant(x.Left)
		case startsWithOp:
			return treeProperty(x.Left, nodes) && treeConstant(x.Right)
		case "IN":
			list, ok := x.Right.(*ast.ListLiteral)
			return ok && treeProperty(x.Left, nodes) && len(list.Elements) != 0 &&
				!slices.ContainsFunc(list.Elements, func(el ast.Expression) bool { return !treeConstant(el) })
		}
	}
	return false
}
