package ir

// path_anchor.go — the node a path of a MATCH is walked from (rmp #3890).
//
// A path is planned from its first node: a bound one is read from the row, any other
// is scanned. In a plan that runs once per row, that scan reads every node per row:
//
//	MATCH (f:Forum) OPTIONAL MATCH (x)<-[:BY]-(p)<-[:HOLDS]-(f)
//
// kept, of the walks from every x, those that end at f. The same pattern written from
// f, `(f)-[:HOLDS]->(p)-[:BY]->(x)`, walks the relationships of f alone.
//
// A pattern matches the same subgraphs from whichever node it is walked (openCypher 9,
// Patterns). A path whose first node is unbound is therefore cut at its first bound
// node, and the part before it reversed:
//
//	(x)-[:A]->(b)-[:B]->(y)   with b bound   =>   (b)<-[:A]-(x), (b)-[:B]->(y)
//
// The parts are paths of one clause, so their relationships stay pairwise distinct.
//
// This is done in the plans that run once per row: an OPTIONAL MATCH over a row, the
// body of a subquery, a pattern comprehension. A MATCH of the statement itself keeps
// the written order. There the equality on the bound node is the key of a hash join,
// which scans once however many rows there are (cypher/hash_join_plan.go), and which of
// the two reads less depends on counts the translator does not have: the physical
// planner decides it for one hop (cypher/bound_end_plan.go, rmp #3897).
//
// A named path of fixed-length hops that is bound at its last node alone is reversed as
// a whole, and its value is put together in the written order ([NamedPath.Reversed]).
//
// A path keeps the order it is written in when
//
//   - it binds a variable-length relationship, or is named and has one: both list the
//     elements in the written order;
//   - it is named and bound before its last node: its parts would be two plans;
//   - its first node has a constant key ([hasConstantKey]). An index may find that node
//     at once, and the bound node may have any number of relationships.

import (
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// anchorPaths returns pat with every path walked from a bound node where the note above
// allows it. bound says which variables are bound before the pattern; those of a path
// are bound for the paths after it. where is the predicate of the clause, or nil.
//
// pat is not modified: a subquery body is shared between executions. reversed holds the
// names of the paths that are walked from their last node, nil for none.
func anchorPaths(pat *ast.Pattern, where ast.Expression, bound func(string) bool, mint func() string) (_ *ast.Pattern, reversed []string) {
	seen := map[string]struct{}{}
	isBound := func(np *ast.NodePattern) bool {
		if np == nil || np.Variable == nil {
			return false
		}
		_, ok := seen[*np.Variable]
		return ok || bound(*np.Variable)
	}
	var paths []*ast.PathPattern // nil until a path changes
	for i, pp := range pat.Paths {
		if parts := cutAtBound(pp, where, isBound, mint); parts != nil {
			if paths == nil {
				paths = slices.Clone(pat.Paths[:i])
			}
			paths = append(paths, parts...)
			if pp.Variable != nil {
				reversed = append(reversed, *pp.Variable)
			}
		} else if paths != nil {
			paths = append(paths, pp)
		}
		for _, v := range pathPatternVars(pp) {
			seen[v] = struct{}{}
		}
	}
	if paths == nil {
		return pat, nil
	}
	out := *pat
	out.Paths = paths
	return &out, reversed
}

// cutAtBound returns the parts of pp, each of which starts at the first bound node of
// pp, or nil when pp is planned as written.
func cutAtBound(pp *ast.PathPattern, where ast.Expression, isBound func(*ast.NodePattern) bool, mint func() string) []*ast.PathPattern {
	if pp == nil || pp.Variable != nil && pathHasVarLength(pp) || pp.Shortest != ast.ShortestNone || pp.Head == nil ||
		pp.Head.Node == nil || isBound(pp.Head.Node) {
		return nil
	}
	head := *pp.Head.Node
	var reversed *ast.PathElement // the part walked so far, from el back to the head
	for el := pp.Head; ; el = el.Next {
		rp := el.Relationship
		if el != pp.Head && (rp == nil || el.Node == nil ||
			rp.Range != nil && rp.Variable != nil && !IsSyntheticVar(*rp.Variable)) {
			return nil
		}
		node := el.Node
		if el == pp.Head {
			node = &head
		}
		reversed = &ast.PathElement{Node: node, Next: reversed}
		if el != pp.Head && isBound(node) {
			if hasConstantKey(&head, where) || pp.Variable != nil && el.Next != nil {
				return nil
			}
			if head.Variable == nil {
				// Inside a path a node is addressed by name.
				name := mint()
				head.Variable = &name
			}
			parts := []*ast.PathPattern{{Variable: pp.Variable, Head: reversed, Pos: pp.Pos, EndPos: pp.EndPos}}
			if el.Next != nil {
				// The first part checks the labels and the map of the node.
				bare := &ast.NodePattern{Variable: node.Variable, Pos: node.Pos, EndPos: node.EndPos}
				parts = append(parts, &ast.PathPattern{
					Head: &ast.PathElement{Node: bare, Next: el.Next}, Pos: pp.Pos, EndPos: pp.EndPos,
				})
			}
			return parts
		}
		if el.Next == nil {
			return nil
		}
		if next := el.Next.Relationship; next != nil {
			r := *next
			r.Direction = reverseDirection(r.Direction)
			reversed.Relationship = &r
		}
	}
}

// reverseDirection returns d as it reads from the other end of the relationship.
func reverseDirection(d ast.RelDirection) ast.RelDirection {
	switch d {
	case ast.RelDirectionOutgoing:
		return ast.RelDirectionIncoming
	case ast.RelDirectionIncoming:
		return ast.RelDirectionOutgoing
	default:
		return d
	}
}

// hasConstantKey reports whether the map of np, or a conjunct of where, compares a
// property or the id of np for equality with a value that reads no variable.
func hasConstantKey(np *ast.NodePattern, where ast.Expression) bool {
	if ml, ok := np.Properties.(*ast.MapLiteral); ok {
		if slices.ContainsFunc(ml.Values, func(v ast.Expression) bool { return !readsAny(v) }) {
			return true
		}
	}
	if np.Variable == nil {
		return false
	}
	isKey := func(e ast.Expression) bool {
		var of ast.Expression
		switch k := e.(type) {
		case *ast.Property:
			of = k.Receiver
		case *ast.FunctionInvocation:
			if len(k.Args) == 1 && len(k.Namespace) == 0 && (strings.EqualFold(k.Name, "id") || strings.EqualFold(k.Name, "elementId")) {
				of = k.Args[0]
			}
		}
		v, ok := of.(*ast.Variable)
		return ok && v.Name == *np.Variable
	}
	var holds func(ast.Expression) bool
	holds = func(e ast.Expression) bool {
		op, ok := e.(*ast.BinaryOp)
		if !ok {
			return false
		}
		switch op.Operator {
		case "AND":
			return holds(op.Left) || holds(op.Right)
		case "=":
			return isKey(op.Left) && !readsAny(op.Right) || isKey(op.Right) && !readsAny(op.Left)
		case "IN":
			return isKey(op.Left) && !readsAny(op.Right)
		}
		return false
	}
	return holds(where)
}

// enterReversed makes names the paths of the clause under translation that are walked
// from their last node ([anchorPaths]) until leave is called.
func (t *translator) enterReversed(names []string) (leave func()) {
	prev := t.reversedPaths
	t.reversedPaths = names
	return func() { t.reversedPaths = prev }
}

// enterPerRow marks what is translated until leave is called as a plan that runs once
// for each row of another.
func (t *translator) enterPerRow() (leave func()) {
	prev := t.perRow
	t.perRow = true
	return func() { t.perRow = prev }
}
