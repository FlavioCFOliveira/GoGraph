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
	keys := newColumnSubst(len(proj.Items))
	var patterns patternKeys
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
		t.addPatternColumns(agg, &patterns, rest)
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
func (t *translator) addPatternColumns(agg *EagerAggregation, keys *patternKeys, e ast.Expression) {
	live := t.facts(agg.Child).live
	for n := range ast.Walk(e) {
		switch n.(type) {
		case *ast.PathPattern, *ast.PatternComprehension, *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
		default:
			continue
		}
		for name := range mentionedNames(n) {
			if !live.has(name) || !keys.first(agg, name) {
				continue
			}
			if value := groupedValue(name, keys.of[name]); value != nil {
				agg.GroupBy = append(agg.GroupBy, name)
				agg.GroupByExprs = append(agg.GroupByExprs, value)
			}
		}
	}
}

// patternKeys is what [translator.addPatternColumns] knows of the grouping keys of one
// aggregation, so that no name goes through all of them (rmp #4131).
type patternKeys struct {
	of   map[string][]ast.Expression // the keys that are a variable or its properties, by the variable
	seen map[string]struct{}         // the names that have a column, or were asked for
}

// first reports whether name has no column in agg and is asked for the first time.
func (k *patternKeys) first(agg *EagerAggregation, name string) bool {
	if k.seen == nil {
		k.of, k.seen = map[string][]ast.Expression{}, map[string]struct{}{}
		for i, key := range agg.GroupByExprs {
			k.seen[agg.GroupBy[i]] = struct{}{}
			e := key
			for p, ok := e.(*ast.Property); ok; p, ok = e.(*ast.Property) {
				e = p.Receiver
			}
			if v, ok := e.(*ast.Variable); ok {
				k.of[v.Name] = append(k.of[v.Name], key)
			}
		}
	}
	if _, ok := k.seen[name]; ok {
		return false
	}
	k.seen[name] = struct{}{}
	return true
}

// groupedValue returns the variable name when it is one of keys, else a map of the
// properties of it that are, nested as they are, or nil when there is none.
func groupedValue(name string, keys []ast.Expression) ast.Expression {
	var props *ast.MapLiteral
	places := map[*ast.MapLiteral]map[string]int{}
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
		addProperty(places, props, path, key)
	}
	if props == nil {
		return nil
	}
	return props
}

// addProperty puts value at path in m. A value already on the way holds it. places holds the
// place of each key in the maps put together so far.
func addProperty(places map[*ast.MapLiteral]map[string]int, m *ast.MapLiteral, path []string, value ast.Expression) {
	last := len(path) == 1
	if places[m] == nil {
		places[m] = map[string]int{}
	}
	i, ok := places[m][path[0]]
	if !ok {
		m.Keys, m.Values = append(m.Keys, path[0]), append(m.Values, nil)
		i = len(m.Keys) - 1
		places[m][path[0]] = i
		if !last {
			m.Values[i] = &ast.MapLiteral{}
		}
	}
	if last {
		m.Values[i] = value
	} else if inner, ok := m.Values[i].(*ast.MapLiteral); ok {
		addProperty(places, inner, path[1:], value)
	}
}

// newAggregateExpr returns the aggregate fn calls, with its value in column name.
func newAggregateExpr(fn *ast.FunctionInvocation, name string) AggregateExpr {
	a := AggregateExpr{OutputName: name, Function: strings.ToLower(fn.Name), Distinct: fn.Distinct}
	if fn.CountStar {
		return a
	}
	if len(fn.Args) >= 1 {
		a.Argument, a.ArgumentExpr = fn.Args[0].String(), fn.Args[0]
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
func containsAggregate(e ast.Expression) bool {
	for n := range ast.WalkRow(e) {
		if fn, ok := n.(*ast.FunctionInvocation); ok && isAggregateFunc(fn.Builtin()) {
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
// AggregateExpr whose OutputName is the synthetic Variable name. The
// analysis refuses an aggregate in the parts [ast.MapParts] leaves out.
func extractAggregatesFromExpr(e ast.Expression, aggs *[]AggregateExpr) ast.Expression {
	if e == nil {
		return nil
	}
	if fn, ok := extractAggFunc(e); ok {
		name := aggregateColumn(len(*aggs))
		*aggs = append(*aggs, newAggregateExpr(fn, name))
		return &ast.Variable{Name: name}
	}
	return ast.MapParts(e, func(part ast.Expression) ast.Expression { return extractAggregatesFromExpr(part, aggs) })
}
