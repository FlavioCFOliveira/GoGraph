package cypher

// shortest_path_elem_split.go — classification of a shortestPath() /
// allShortestPaths() WHERE into per-element and whole-path conjuncts
// (rmp #3315). The semantic argument for pruning on the per-element part is in
// cypher/exec/shortest_path_elem.go.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
)

// elemPredicateSplit is the WHERE of a shortest-path binding split by
// [splitShortestPathElemPredicates]. Each field is the AND of its conjuncts, or
// nil when there are none.
type elemPredicateSplit struct {
	// node holds the `all/none(x IN nodes(p) WHERE φ(x))` conjuncts.
	node ast.Expression
	// rel holds the `all/none(x IN relationships(p) WHERE φ(x))` conjuncts, and those
	// over the relationship-list variable, which is the same list.
	rel ast.Expression
	// rest holds every other conjunct, evaluated on the whole path.
	rest ast.Expression
	// rowInvariant reports that every node and rel conjunct's φ reads no
	// variable but its own element (parameters aside), so its verdicts are the
	// same for every input row and may be shared by a single-source search
	// across rows (rmp #3320). It is true when node and rel are both nil.
	rowInvariant bool
}

// splitShortestPathElemPredicates splits pred, the WHERE fused onto the
// shortest-path binding of pathVar (relVar is its relationship-list variable,
// or empty), into per-element and whole-path conjuncts.
//
// A conjunct is per-element when it is `all(x IN nodes(p) WHERE φ)`,
// `none(x IN nodes(p) WHERE φ)`, or the same over relationships(p) or relVar, with p
// the path variable itself, and φ is element-local: it references neither the path
// variable nor the relationship-list variable, and is built only from
// expression forms whose variable references are fully visible (no
// subquery, pattern, comprehension or reduce) and from deterministic,
// non-aggregating built-in functions. Every other variable φ may read — the
// endpoints, any variable bound before the pattern, a parameter — has a single
// value for the whole search of one input row.
//
// any() and single() are not per-element: whether a path satisfies them depends
// on more than one element at a time, so they stay in rest.
func splitShortestPathElemPredicates(pred ast.Expression, pathVar, relVar string) elemPredicateSplit {
	out := elemPredicateSplit{rowInvariant: true}
	for _, c := range splitConjuncts(pred) {
		switch elemConjunctKind(c, pathVar, relVar) {
		case elemKindNode:
			out.node = andExpr(out.node, c)
			out.rowInvariant = out.rowInvariant && elemRowInvariant(c)
		case elemKindRel:
			out.rel = andExpr(out.rel, c)
			out.rowInvariant = out.rowInvariant && elemRowInvariant(c)
		default:
			out.rest = andExpr(out.rest, c)
		}
	}
	return out
}

// elemRowInvariant reports whether the per-element conjunct c (already
// classified by [elemConjunctKind]) reads no variable but its own iteration
// variable. Every form [elemLocal] accepts exposes its variable references, so
// the walk is complete.
func elemRowInvariant(c ast.Expression) bool {
	fn, ok := c.(*ast.FunctionInvocation)
	if !ok || len(fn.Args) != 1 {
		return false
	}
	lc, ok := fn.Args[0].(*ast.ListComprehension)
	if !ok {
		return false
	}
	return elemExprOK(lc.Predicate, func(name string) bool { return name == lc.Variable })
}

type elemKind uint8

const (
	elemKindNone elemKind = iota
	elemKindNode
	elemKindRel
)

// elemConjunctKind classifies one conjunct; see
// [splitShortestPathElemPredicates].
func elemConjunctKind(c ast.Expression, pathVar, relVar string) elemKind {
	fn, ok := c.(*ast.FunctionInvocation)
	if !ok || len(fn.Args) != 1 || fn.Distinct {
		return elemKindNone
	}
	if name := fn.Builtin(); name != "all" && name != "none" {
		return elemKindNone
	}
	lc, ok := fn.Args[0].(*ast.ListComprehension)
	if !ok || lc.Predicate == nil || lc.Projection != nil {
		return elemKindNone
	}
	if lc.Variable == "" || lc.Variable == pathVar || (relVar != "" && lc.Variable == relVar) {
		return elemKindNone
	}
	if v, isVar := lc.Source.(*ast.Variable); isVar && relVar != "" && v.Name == relVar && elemLocal(lc.Predicate, pathVar, relVar) {
		return elemKindRel
	}
	src, ok := lc.Source.(*ast.FunctionInvocation)
	if !ok || len(src.Args) != 1 || src.Distinct {
		return elemKindNone
	}
	if v, vok := src.Args[0].(*ast.Variable); !vok || v.Name != pathVar {
		return elemKindNone
	}
	var kind elemKind
	switch src.Builtin() {
	case "nodes":
		kind = elemKindNode
	case "relationships":
		kind = elemKindRel
	default:
		return elemKindNone
	}
	if !elemLocal(lc.Predicate, pathVar, relVar) {
		return elemKindNone
	}
	return kind
}

// elemLocal reports whether φ is element-local: it is built only from the
// expression forms below, references neither pathVar nor relVar, and calls only
// deterministic, non-aggregating built-in functions. Any other form makes the
// answer false, which keeps the conjunct on the whole-path (unpruned) route.
func elemLocal(e ast.Expression, pathVar, relVar string) bool {
	return elemExprOK(e, func(name string) bool {
		return name != pathVar && (relVar == "" || name != relVar)
	})
}

// elemExprOK reports whether e is built only from the expression forms below,
// calls only deterministic, non-aggregating built-in functions, and references
// only variables varOK accepts.
func elemExprOK(e ast.Expression, varOK func(string) bool) bool {
	switch n := e.(type) {
	case nil:
		return true
	case *ast.Variable:
		return varOK(n.Name)
	case *ast.Parameter, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BoolLiteral, *ast.NullLiteral:
		return true
	case *ast.Property:
		return elemExprOK(n.Receiver, varOK)
	case *ast.LabelPredicate:
		return elemExprOK(n.Receiver, varOK)
	case *ast.BinaryOp:
		return elemExprOK(n.Left, varOK) && elemExprOK(n.Right, varOK)
	case *ast.UnaryOp:
		return elemExprOK(n.Operand, varOK)
	case *ast.FunctionInvocation:
		if len(n.Namespace) != 0 || n.Distinct || n.CountStar || !elemDeterministicFunc(n) {
			return false
		}
		for _, a := range n.Args {
			if !elemExprOK(a, varOK) {
				return false
			}
		}
		return true
	case *ast.SubscriptExpr:
		return elemExprOK(n.Expr, varOK) && elemExprOK(n.Index, varOK)
	case *ast.SliceExpr:
		return elemExprOK(n.Expr, varOK) && elemExprOK(n.From, varOK) &&
			elemExprOK(n.To, varOK)
	case *ast.CaseExpression:
		if !elemExprOK(n.Subject, varOK) || !elemExprOK(n.ElseExpr, varOK) {
			return false
		}
		for _, alt := range n.Alternatives {
			if !elemExprOK(alt.Condition, varOK) || !elemExprOK(alt.Consequent, varOK) {
				return false
			}
		}
		return true
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if !elemExprOK(el, varOK) {
				return false
			}
		}
		return true
	}
	return false
}

// elemDeterministicFunc reports whether a function call may appear in an
// element-local φ. The pruned search evaluates φ once per element and input
// row, whereas the whole-path search evaluates it once per element per
// candidate path; the two agree only for a function whose result depends on
// its arguments alone, or on the instant of the statement. Aggregates are rejected by the caller's flags and are
// invalid in WHERE anyway.
func elemDeterministicFunc(fn *ast.FunctionInvocation) bool {
	return !changesInStatement(fn)
}

// changesInStatement asks the list of package ir whether a call can give another value in the next
// row of the statement. A pass asks it when it changes only how often, or for which rows, an
// expression is evaluated.
var changesInStatement = planseam.ChangesInStatement[func(*ast.FunctionInvocation) bool]()

// andExpr returns acc AND c, or c when acc is nil.
func andExpr(acc, c ast.Expression) ast.Expression {
	if acc == nil {
		return c
	}
	return &ast.BinaryOp{Operator: "AND", Left: acc, Right: c}
}
