package ir

// shortest_conditions.go — the conditions a shortestPath() or allShortestPaths() is
// searched under (rmp #4104).
//
// Such a binding is the shortest path among those that satisfy the conditions of its
// MATCH, so a condition that reads the path, or the list of its relationships, is part of
// the search: tested on the path found without it, it loses the row although a longer path
// satisfies it. Which conditions these are is known here alone, where the WHERE is that of
// the MATCH. In the plan a WHERE of a later WITH, which filters the paths found, looks the
// same.
//
// The rule is that of Neo4j's planShortestRelationships: a path is searched under every
// conjunct that reads its variables and no variable bound later. The other paths of the
// clause come first ([shortestLast]), so a conjunct belongs to the last shortest path it
// reads, in the written order. The map of the relationship is one more conjunct.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// takeSearchConds records, for each shortest path of pat, the conjuncts of where, of the
// late map entries ([splitLateProps]) and of its own relationship map that it is searched
// under ([translator.matchShortestPath] takes them). It returns the late entries and the
// predicate that are left to filter the rows of the clause.
func (t *translator) takeSearchConds(pat *ast.Pattern, where ast.Expression, late []lateProps) (ast.Expression, []lateProps) {
	var paths []*ast.PathPattern // shortest paths, the last first
	for _, pp := range pat.Paths {
		if pp != nil && pp.Shortest != ast.ShortestNone {
			paths = append([]*ast.PathPattern{pp}, paths...)
		}
	}
	if len(paths) == 0 {
		return where, late
	}
	conds := make(map[*ast.PathPattern]ast.Expression, len(paths))
	// take gives c to the path that is searched under it, or reports that none is.
	take := func(c ast.Expression) bool {
		for _, pp := range paths {
			if readsFree(c, pathVarOf(pp)) || readsFree(c, relVarOf(pp)) {
				conds[pp] = andExpr(conds[pp], c)
				return true
			}
		}
		return false
	}
	for _, pp := range paths {
		if rp := shortestRel(pp); rp != nil && rp.Properties != nil && pathVarOf(pp) != "" {
			rels := &ast.FunctionInvocation{Name: "relationships", Args: []ast.Expression{&ast.Variable{Name: pathVarOf(pp)}}, Internal: true}
			if sel, ok := t.matchApplyVarLengthRelFilter(rp, rels, nil).(*Selection); ok {
				take(sel.PredicateExpr)
			}
		}
	}
	var rest ast.Expression
	for _, c := range conjuncts(where, nil) {
		if !take(c) {
			rest = andExpr(rest, c)
		}
	}
	var kept []lateProps
	for _, l := range late {
		var cs []ast.Expression
		for sel, ok := t.applyLateProps([]lateProps{l}, nil).(*Selection); ok && sel != nil; sel, ok = sel.Child.(*Selection) {
			cs = append(cs, sel.PredicateExpr)
		}
		var left ast.Expression
		taken := false
		for _, c := range cs {
			if take(c) {
				taken = true
			} else {
				left = andExpr(left, c)
			}
		}
		if !taken {
			kept = append(kept, l)
		} else {
			rest = andExpr(rest, left)
		}
	}
	if t.searchConds == nil {
		t.searchConds = conds
		return rest, kept
	}
	for pp, c := range conds {
		t.searchConds[pp] = c
	}
	return rest, kept
}

// conjuncts appends to out the operands of the AND e, or e itself when it is none.
func conjuncts(e ast.Expression, out []ast.Expression) []ast.Expression {
	if e == nil {
		return out
	}
	if and, ok := e.(*ast.BinaryOp); ok && and.Operator == "AND" {
		return conjuncts(and.Right, conjuncts(and.Left, out))
	}
	return append(out, e)
}

func pathVarOf(pp *ast.PathPattern) string {
	if pp.Variable == nil {
		return ""
	}
	return *pp.Variable
}

func relVarOf(pp *ast.PathPattern) string {
	if rp := shortestRel(pp); rp != nil && rp.Variable != nil {
		return *rp.Variable
	}
	return ""
}

// shortestRel returns the relationship pattern of the shortest path pp, or nil.
func shortestRel(pp *ast.PathPattern) *ast.RelationshipPattern {
	if pp.Head == nil || pp.Head.Next == nil {
		return nil
	}
	return pp.Head.Next.Relationship
}

// readsFree reports whether e reads the variable name, not counting where a list
// comprehension, a quantifier or a reduce of e binds the name to something else.
func readsFree(e ast.Expression, name string) bool {
	if name == "" {
		return false
	}
	return walkFree(e, func(_ ast.Node, read string) bool { return read == name })
}

// ReadsRow reports whether the value of e may depend on the row it is evaluated over: e reads
// a variable that no comprehension or reduce of e binds, or it holds a pattern, a subquery or a
// node of a kind that [ast.ReadsPartsOnly] does not know.
func ReadsRow(e ast.Expression) bool {
	return walkFree(e, func(n ast.Node, read string) bool { return read != "" || !ast.ReadsPartsOnly(n) })
}

// walkFree reports whether found accepts a node of e. read is the variable that the node reads
// or names in a pattern, and empty when it names none or one that a list comprehension, a
// quantifier or a reduce of e binds there.
func walkFree(e ast.Expression, found func(n ast.Node, read string) bool) bool {
	binds := map[ast.Node][]string{} // the parts of e in which names are bound anew
	bound := map[string]int{}        // how many of them are open, for each name
	ok := false
	ast.WalkScopes(e, func(n ast.Node) bool {
		for _, name := range binds[n] {
			bound[name]++
		}
		var read *string
		switch x := n.(type) {
		case *ast.Variable:
			read = &x.Name
		case *ast.NodePattern:
			read = x.Variable
		case *ast.RelationshipPattern:
			read = x.Variable
		case *ast.ListComprehension:
			names := []string{x.Variable}
			binds[x.Predicate], binds[x.Projection] = names, names
		case *ast.ReduceExpr:
			binds[x.Projection] = []string{x.AccVar, x.ElemVar}
		}
		if read != nil && bound[*read] == 0 {
			ok = found(n, *read)
		} else {
			ok = found(n, "")
		}
		return !ok
	}, func(n ast.Node) {
		for _, name := range binds[n] {
			bound[name]--
		}
	})
	return ok
}
