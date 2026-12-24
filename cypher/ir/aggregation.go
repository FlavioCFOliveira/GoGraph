package ir

import (
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// aggregation.go — translation of a RETURN / WITH projection that aggregates.
//
// [hasAggregate] tells whether a projection calls an aggregate function and
// [translator.aggregate] translates one that does, into an EagerAggregation under a
// Projection.
//
// Recognised aggregate function names (case-insensitive, no namespace prefix):
//
//	count, sum, avg, min, max, collect
//
// count(*) is recognised when the argument list is empty or contains a single
// star literal (represented as the string "*").

// aggFunctions is the set of aggregate function names that trigger aggregation.
//
// All names are compared case-insensitively via [isAggregateFunc]. The set
// covers the openCypher TCK built-ins; missing entries cause the function to
// be treated as a scalar — which produces wrong results because the planner
// then refuses to emit an EagerAggregation.
var aggFunctions = map[string]bool{
	"count":          true,
	"sum":            true,
	"avg":            true,
	"min":            true,
	"max":            true,
	"collect":        true,
	"stdev":          true,
	"stdevp":         true,
	"percentilecont": true,
	"percentiledisc": true,
}

// isAggregateFunc reports whether name (lower-cased, no namespace) is an
// aggregate function.
func isAggregateFunc(name string) bool {
	return aggFunctions[strings.ToLower(name)]
}

// IsAggregateFunc reports whether name (case-insensitive, no namespace) is a
// Cypher aggregate function (count, sum, avg, min, max, collect, stdev,
// percentileCont, percentileDisc, …). It is the exported form of the internal
// aggregate-name check, used by the physical planner (#1682) to keep its
// morsel-parallel fused-scan recognizer's notion of "scalar" consistent with the
// IR translator's notion of "aggregate".
func IsAggregateFunc(name string) bool {
	return isAggregateFunc(name)
}

// hasAggregate reports whether an item of proj calls an aggregate function, at any
// depth.
func hasAggregate(proj *ast.Projection) bool {
	return proj != nil && slices.ContainsFunc(proj.Items, func(it *ast.ProjectionItem) bool {
		return containsAggregate(it.Expr)
	})
}

// aggregate translates proj, which calls an aggregate function, over child: it returns
// the [EagerAggregation] and the items of the [Projection] above it.
//
// An item without an aggregate is a grouping key. The aggregation evaluates the keys
// and the arguments of the aggregates over the rows of child, one column for each, and
// the items above read those columns only: a key or a lone aggregate is a reference to
// its column, and in a larger expression every aggregate and every projected key is
// replaced by one, so `RETURN a.k AS y, a.k + count(*)` adds the count to y.
//
// A column takes the name of its item, unless the name means something else to an
// expression of proj ([translator.namesBelow]). Then it takes a name of the
// translator's own, and only the projection gives it the alias. So a name below the
// projection is always the variable the expression was written over, never the alias of
// a neighbour (rmp #3870, #3871).
func (t *translator) aggregate(proj *ast.Projection, child LogicalPlan) (*EagerAggregation, []ProjectionItem) {
	below := t.namesBelow(proj, child)
	agg := &EagerAggregation{Child: child}
	keys := columnSubst{}
	columns := make([]string, len(proj.Items))
	addKey := func(name string, e ast.Expression) {
		agg.GroupBy = append(agg.GroupBy, name)
		agg.GroupByExprs = append(agg.GroupByExprs, e)
		keys.add(e, name)
	}
	for i, it := range proj.Items {
		if containsAggregate(it.Expr) {
			continue
		}
		name := projectionColumnName(it)
		if v, ok := it.Expr.(*ast.Variable); (!ok || v.Name != name) && below(name) {
			name = keyColumn(len(agg.GroupBy))
		}
		columns[i] = name
		addKey(name, it.Expr)
	}

	items := make([]ProjectionItem, len(proj.Items))
	for i, it := range proj.Items {
		items[i] = ProjectionItem{Name: projectionColumnName(it), Expression: it.Expr.String()}
		if columns[i] != "" {
			items[i].Expr = &ast.Variable{Name: columns[i]}
			continue
		}
		if fn, ok := extractAggFunc(it.Expr); ok {
			name := items[i].Name
			if below(name) {
				name = aggregateColumn(len(agg.Aggregates))
			}
			agg.Aggregates = append(agg.Aggregates, newAggregateExpr(fn, name))
			items[i].Expr = &ast.Variable{Name: name}
			continue
		}
		rest := extractAggregatesFromExpr(it.Expr, &agg.Aggregates)
		t.addPatternColumns(agg, rest)
		items[i].Expr = keys.subst(rest)
		items[i].Expression = items[i].Expr.String()
	}
	return agg, items
}

// keyColumn and aggregateColumn name the column of grouping key i and of aggregate i
// when the name of its item cannot.
func keyColumn(i int) string       { return fmt.Sprintf("__key_%d", i) }
func aggregateColumn(i int) string { return fmt.Sprintf("__agg_%d", i) }

// namesBelow reports which names mean something to the expressions of proj, evaluated
// over child: those of the variables in scope and those the expressions mention, which
// may be bound by a pattern inside them, as `a` in `COUNT { MATCH (a) }`. A column of
// such a name would be taken for that variable.
func (t *translator) namesBelow(proj *ast.Projection, child LogicalPlan) func(string) bool {
	live := t.facts(child).live
	mentioned := make(map[string]struct{})
	for _, it := range proj.Items {
		for name := range mentionedNames(it.Expr) {
			mentioned[name] = struct{}{}
		}
	}
	return func(name string) bool {
		_, ok := mentioned[name]
		return ok || live.has(name)
	}
}

// mentionedNames yields the name of every variable reference and every pattern variable
// under root, with repetitions.
func mentionedNames(root ast.Node) iter.Seq[string] {
	return func(yield func(string) bool) {
		for n := range ast.Walk(root) {
			if name := mentionedName(n); name != nil && !yield(*name) {
				return
			}
		}
	}
}

// mentionedName returns the name n itself mentions, or nil.
func mentionedName(n ast.Node) *string {
	switch v := n.(type) {
	case *ast.Variable:
		return &v.Name
	case *ast.NodePattern:
		return v.Variable
	case *ast.RelationshipPattern:
		return v.Variable
	case *ast.PathPattern:
		return v.Variable
	case *ast.PatternComprehension:
		return v.Variable
	}
	return nil
}

// addPatternColumns gives agg a column for every variable that a pattern or a subquery of
// e, an item over agg, reads and that has none of its own name. They read variables by
// name, where [columnSubst] replaces nothing.
//
// The semantic analyser admits two such variables. One is a grouping key under an alias:
// the column holds it again. Of the other only properties are grouping keys, and only
// those are read: the column holds a map of them. The grouping keys determine both, so
// the groups stay the same.
func (t *translator) addPatternColumns(agg *EagerAggregation, e ast.Expression) {
	live := t.facts(agg.Child).live
	for n := range ast.Walk(e) {
		switch n.(type) {
		case *ast.PathPattern, *ast.PatternComprehension, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
		default:
			continue
		}
		for name := range mentionedNames(n) {
			if !live.has(name) || slices.Contains(agg.GroupBy, name) {
				continue
			}
			if value := groupedValue(name, agg.GroupByExprs); value != nil {
				agg.GroupBy = append(agg.GroupBy, name)
				agg.GroupByExprs = append(agg.GroupByExprs, value)
			}
		}
	}
}

// groupedValue returns the variable name when it is one of keys, else a map of the
// properties of it that are, nested as they are, or nil when there is none.
func groupedValue(name string, keys []ast.Expression) ast.Expression {
	var props *ast.MapLiteral
	for _, key := range keys {
		if v, ok := key.(*ast.Variable); ok && v.Name == name {
			return key
		}
		var path []string
		e := key
		for {
			p, ok := e.(*ast.Property)
			if !ok {
				break
			}
			path = append(path, p.Key)
			e = p.Receiver
		}
		if v, ok := e.(*ast.Variable); !ok || v.Name != name || len(path) == 0 {
			continue
		}
		if props == nil {
			props = &ast.MapLiteral{}
		}
		slices.Reverse(path)
		addProperty(props, path, key)
	}
	if props == nil {
		return nil
	}
	return props
}

// addProperty puts value at path in m. A value already on the way holds it.
func addProperty(m *ast.MapLiteral, path []string, value ast.Expression) {
	last := len(path) == 1
	i := slices.Index(m.Keys, path[0])
	if i < 0 {
		m.Keys, m.Values = append(m.Keys, path[0]), append(m.Values, nil)
		i = len(m.Keys) - 1
		if !last {
			m.Values[i] = &ast.MapLiteral{}
		}
	}
	if last {
		m.Values[i] = value
	} else if inner, ok := m.Values[i].(*ast.MapLiteral); ok {
		addProperty(inner, path[1:], value)
	}
}

// newAggregateExpr returns the aggregate fn calls, with its value in column name.
func newAggregateExpr(fn *ast.FunctionInvocation, name string) AggregateExpr {
	a := AggregateExpr{OutputName: name, Function: strings.ToLower(fn.Name), Distinct: fn.Distinct}
	if fn.CountStar {
		return a
	}
	if len(fn.Args) >= 1 {
		if arg := fn.Args[0].String(); arg != "*" {
			a.Argument, a.ArgumentExpr = arg, fn.Args[0]
		}
	}
	if len(fn.Args) >= 2 {
		a.SecondArgExpr = fn.Args[1]
	}
	return a
}

// extractAggFunc returns the FunctionInvocation if expr is (or wraps) an
// aggregate function call with no namespace, otherwise returns nil, false.
func extractAggFunc(expr ast.Expression) (*ast.FunctionInvocation, bool) {
	fn, ok := expr.(*ast.FunctionInvocation)
	if !ok {
		return nil, false
	}
	// Neither a namespace-qualified call (e.g. apoc.agg.sum) nor a call of a function
	// of the host is a built-in aggregate.
	if !isAggregateFunc(fn.Builtin()) {
		return nil, false
	}
	return fn, true
}

// containsAggregate reports whether e or any of its sub-expressions contains
// a call to a built-in aggregate function (count/sum/avg/min/max/collect/
// stdev/stdevp/percentileCont/percentileDisc). Used to decide whether a
// projection item that is not itself a bare aggregate call should still
// trigger EagerAggregation insertion.
func containsAggregate(e ast.Expression) bool { // per-AST-node dispatch
	if e == nil {
		return false
	}
	switch n := e.(type) {
	case *ast.FunctionInvocation:
		if _, ok := extractAggFunc(n); ok {
			return true
		}
		for _, a := range n.Args {
			if containsAggregate(a) {
				return true
			}
		}
	case *ast.BinaryOp:
		return containsAggregate(n.Left) || containsAggregate(n.Right)
	case *ast.UnaryOp:
		return containsAggregate(n.Operand)
	case *ast.Property:
		return containsAggregate(n.Receiver)
	case *ast.SubscriptExpr:
		return containsAggregate(n.Expr) || containsAggregate(n.Index)
	case *ast.SliceExpr:
		return containsAggregate(n.Expr) || containsAggregate(n.From) || containsAggregate(n.To)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if containsAggregate(el) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, v := range n.Values {
			if containsAggregate(v) {
				return true
			}
		}
	case *ast.CaseExpression:
		if containsAggregate(n.Subject) || containsAggregate(n.ElseExpr) {
			return true
		}
		for _, alt := range n.Alternatives {
			if containsAggregate(alt.Condition) || containsAggregate(alt.Consequent) {
				return true
			}
		}
	case *ast.MapProjection:
		if containsAggregate(n.Subject) {
			return true
		}
		for _, it := range n.Items {
			if it != nil && containsAggregate(it.Value) {
				return true
			}
		}
	case *ast.ReduceExpr:
		if containsAggregate(n.Init) || containsAggregate(n.Source) || containsAggregate(n.Projection) {
			return true
		}
	case *ast.ListComprehension:
		// The Source expression sits in the outer scope — its
		// aggregates DO count toward the surrounding projection. The
		// Predicate/Projection run per element with v.Variable in
		// scope and are not eligible to introduce outer aggregates,
		// but a stray aggregate inside still surfaces the same
		// outer-scope rules; descend conservatively.
		if containsAggregate(n.Source) || containsAggregate(n.Predicate) || containsAggregate(n.Projection) {
			return true
		}
	}
	return false
}

// extractAggregatesFromExpr walks e and replaces every aggregate
// FunctionInvocation with a fresh Variable reference. The returned
// rewritten expression evaluates against the EagerAggregation output row
// (which carries one column per registered aggregate at a synthetic
// name). Each extracted aggregate is appended to *aggs as an
// AggregateExpr whose OutputName is the synthetic Variable name.
func extractAggregatesFromExpr(e ast.Expression, aggs *[]AggregateExpr) ast.Expression { // per-AST-node dispatch
	if e == nil {
		return nil
	}
	if fn, ok := extractAggFunc(e); ok {
		name := aggregateColumn(len(*aggs))
		*aggs = append(*aggs, newAggregateExpr(fn, name))
		return &ast.Variable{Name: name}
	}
	switch n := e.(type) {
	case *ast.BinaryOp:
		cp := *n
		cp.Left = extractAggregatesFromExpr(n.Left, aggs)
		cp.Right = extractAggregatesFromExpr(n.Right, aggs)
		return &cp
	case *ast.UnaryOp:
		cp := *n
		cp.Operand = extractAggregatesFromExpr(n.Operand, aggs)
		return &cp
	case *ast.Property:
		cp := *n
		cp.Receiver = extractAggregatesFromExpr(n.Receiver, aggs)
		return &cp
	case *ast.SubscriptExpr:
		cp := *n
		cp.Expr = extractAggregatesFromExpr(n.Expr, aggs)
		cp.Index = extractAggregatesFromExpr(n.Index, aggs)
		return &cp
	case *ast.FunctionInvocation:
		cp := *n
		cp.Args = make([]ast.Expression, len(n.Args))
		for i, a := range n.Args {
			cp.Args[i] = extractAggregatesFromExpr(a, aggs)
		}
		return &cp
	case *ast.ReduceExpr:
		cp := *n
		cp.Init = extractAggregatesFromExpr(n.Init, aggs)
		cp.Source = extractAggregatesFromExpr(n.Source, aggs)
		cp.Projection = extractAggregatesFromExpr(n.Projection, aggs)
		return &cp
	case *ast.ListComprehension:
		cp := *n
		cp.Source = extractAggregatesFromExpr(n.Source, aggs)
		// Predicate/Projection run per-element after the Source has
		// been collected; we still pass through the walker so any
		// (uncommon) aggregate is registered. The same conservative
		// stance as containsAggregate.
		cp.Predicate = extractAggregatesFromExpr(n.Predicate, aggs)
		cp.Projection = extractAggregatesFromExpr(n.Projection, aggs)
		return &cp
	case *ast.MapLiteral:
		cp := *n
		cp.Values = make([]ast.Expression, len(n.Values))
		for i, v := range n.Values {
			cp.Values[i] = extractAggregatesFromExpr(v, aggs)
		}
		return &cp
	case *ast.MapProjection:
		cp := *n
		cp.Subject = extractAggregatesFromExpr(n.Subject, aggs)
		cp.Items = make([]*ast.MapProjectionItem, len(n.Items))
		for i, it := range n.Items {
			if cp.Items[i] = it; it != nil && containsAggregate(it.Value) {
				itCp := *it
				itCp.Value = extractAggregatesFromExpr(it.Value, aggs)
				cp.Items[i] = &itCp
			}
		}
		return &cp
	case *ast.ListLiteral:
		cp := *n
		cp.Elements = make([]ast.Expression, len(n.Elements))
		for i, el := range n.Elements {
			cp.Elements[i] = extractAggregatesFromExpr(el, aggs)
		}
		return &cp
	case *ast.SliceExpr:
		cp := *n
		cp.Expr = extractAggregatesFromExpr(n.Expr, aggs)
		cp.From = extractAggregatesFromExpr(n.From, aggs)
		cp.To = extractAggregatesFromExpr(n.To, aggs)
		return &cp
	case *ast.CaseExpression:
		cp := *n
		cp.Subject = extractAggregatesFromExpr(n.Subject, aggs)
		cp.ElseExpr = extractAggregatesFromExpr(n.ElseExpr, aggs)
		cp.Alternatives = make([]*ast.CaseAlternative, len(n.Alternatives))
		for i, alt := range n.Alternatives {
			altCp := *alt
			altCp.Condition = extractAggregatesFromExpr(alt.Condition, aggs)
			altCp.Consequent = extractAggregatesFromExpr(alt.Consequent, aggs)
			cp.Alternatives[i] = &altCp
		}
		return &cp
	}
	return e
}
