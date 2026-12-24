package ast

import (
	"math"
	"strings"
)

// Complexity is how far the recursions over a statement can go.
type Complexity struct {
	// Steps bounds the length of the plan chain, and the nesting the statement can give
	// to a list or map value. Each of these is one step: a query or UNION branch; a
	// clause (two for WITH, which can aggregate and project), and its WHERE, DISTINCT, ORDER BY, SKIP and LIMIT; a pattern part; a
	// relationship pattern; an item of SET, REMOVE or DELETE; and every level of lists
	// and maps that UNWIND, WITH, RETURN or CALL builds, as `WITH [a] AS a` nests the
	// value of the clause before it.
	Steps int
	// Depth is the number of levels of the tree, chains such as `a.b.c` and `a[0][1]`
	// included.
	Depth int
}

// Measure returns the complexity of the tree of root. It stops at the first excess: when Depth or Steps
// is above maxDepth or maxSteps, both of them positive, the other one is a partial
// count. It recurses at most maxDepth levels, so it is safe on a tree of any size.
func Measure(root Node, maxSteps, maxDepth int) Complexity {
	var c Complexity
	w := walker{maxDepth: maxDepth, once: true}
	w.yield = func(n Node) bool {
		c.Depth = max(c.Depth, w.depth)
		c.Steps += w.steps(n)
		return c.Steps <= maxSteps
	}
	w.node(root)
	if w.tooDeep {
		c.Depth = maxDepth + 1
	}
	return c
}

// steps returns the steps n itself adds to [Complexity.Steps].
func (w *walker) steps(node Node) int {
	left := w.maxDepth - w.depth
	switch n := node.(type) {
	case *SingleQuery, *Match, *OptionalMatch, *CallSubquery, *Create, *Merge, *Foreach, *Where, *PathPattern, *RelationshipPattern:
		return 1
	case *Return:
		return 1 + n.Projection.steps(left)
	case *With:
		return 2 + n.Projection.steps(left)
	case *Unwind:
		return 1 + nesting(n.Expr, left)
	case *Call:
		return 1 + nestingOf(n.Args, left)
	case *Set:
		return 1 + len(n.Items)
	case *Remove:
		return 1 + len(n.Items)
	case *Delete:
		return 1 + len(n.Expressions)
	case *DetachDelete:
		return 1 + len(n.Expressions)
	}
	return 0
}

func (p *Projection) steps(maxDepth int) int {
	if p == nil {
		return 0
	}
	n := 0
	for _, item := range p.Items {
		if item != nil {
			n = max(n, nesting(item.Expr, maxDepth))
		}
	}
	if p.Distinct {
		n++
	}
	if len(p.OrderBy) > 0 {
		n++
	}
	if p.Skip != nil {
		n++
	}
	if p.Limit != nil {
		n++
	}
	return n
}

// ValueNesting returns a bound on the levels of lists and maps e puts around the values
// of its variables: 2 for `[1, {k: a}]`. The body of a subquery counts with its steps.
func ValueNesting(e Expression) int {
	return nesting(e, math.MaxInt) + Measure(e, math.MaxInt, math.MaxInt).Steps
}

// nestingOf is [nesting] of the deepest element of list.
func nestingOf(list []Expression, depth int) int {
	n := 0
	for _, e := range list {
		n = max(n, nesting(e, depth))
	}
	return n
}

// nesting returns the levels of lists and maps e puts around the values of its
// variables, looking at most depth levels into e. The body of a subquery is not counted.
func nesting(e Expression, depth int) int {
	if depth <= 0 {
		return 0
	}
	depth--
	switch n := e.(type) {
	case *ListLiteral:
		return 1 + nestingOf(n.Elements, depth)
	case *MapLiteral:
		return 1 + nestingOf(n.Values, depth)
	case *MapProjection:
		deepest := 0
		for _, item := range n.Items {
			if item != nil {
				deepest = max(deepest, nesting(item.Value, depth))
			}
		}
		return 1 + deepest
	case *ListComprehension:
		return 1 + nesting(n.Source, depth) + nesting(n.Projection, depth)
	case *PatternComprehension:
		return 1 + nesting(n.Projection, depth)
	case *CollectSubquery:
		return 1
	case *ReduceExpr:
		return nesting(n.Init, depth) + nesting(n.Source, depth) + nesting(n.Projection, depth)
	case *FunctionInvocation:
		deepest := nestingOf(n.Args, depth)
		if strings.EqualFold(n.Name, "collect") {
			deepest++
		}
		return deepest
	case *BinaryOp:
		return max(nesting(n.Left, depth), nesting(n.Right, depth))
	case *CaseExpression:
		deepest := nesting(n.ElseExpr, depth)
		for _, alt := range n.Alternatives {
			if alt != nil {
				deepest = max(deepest, nesting(alt.Consequent, depth))
			}
		}
		return deepest
	case *SubscriptExpr:
		return nesting(n.Expr, depth)
	case *SliceExpr:
		return nesting(n.Expr, depth)
	case *Property:
		return nesting(n.Receiver, depth)
	}
	return 0
}
