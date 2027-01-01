package ir_test

// shortest_conditions_test.go — which conditions a shortest path is searched under, in
// every place a MATCH stands (rmp #4104).

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestShortestPathSearchConditions_4104(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		one  = "MATCH p = shortestPath((a)-[r*]->(c)) WHERE size(r) > 1 AND a.k = 1 AND length(p) > 1"
		with = "MATCH p = shortestPath((a)-[r*]->(c)) WITH p WHERE length(p) > 1"
	)
	search, filter := []string{"((size(r) > 1) AND (length(p) > 1))"}, []string{"(a.k = 1)"}
	for _, c := range []struct {
		query           string
		search, filters []string
	}{
		{one + " RETURN p", search, filter},
		{"MATCH (a), (c) " + one + " RETURN p", search, filter},
		{"MATCH (a), (c) OPTIONAL " + one + " RETURN p", search, filter},
		{"MATCH (a), (c) CALL { WITH a, c " + one + " RETURN p } RETURN p", search, filter},
		{"MATCH (a), (c) WHERE EXISTS { " + one + " } RETURN a", search, filter},
		{"MATCH (a), (c) WHERE NOT EXISTS { " + one + " RETURN p } RETURN a", search, filter},
		{with + " RETURN p", nil, []string{"(length(p) > 1)"}},
		{"MATCH (a), (c) CALL { WITH a, c " + with + " RETURN p } RETURN p", nil, []string{"(length(p) > 1)"}},
	} {
		q, err := parser.Parse(c.query)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		for n := range ast.Walk(q) {
			// The parser does not mark the paths of a subquery.
			if pp, ok := n.(*ast.PathPattern); ok && pp.Variable != nil {
				pp.Shortest = ast.ShortestSingle
			}
		}
		plan, err := ir.FromAST(q)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		var inSearch, filters []string
		paths := 0
		var walk func(p ir.LogicalPlan)
		walk = func(p ir.LogicalPlan) {
			switch x := p.(type) {
			case *ir.ShortestPath:
				paths++
			case *ir.Selection:
				if _, above := x.Child.(*ir.ShortestPath); x.InSearch && above {
					inSearch = append(inSearch, x.Predicate)
				} else {
					filters = append(filters, x.Predicate)
				}
			}
			for _, k := range p.Children() {
				walk(k)
			}
		}
		walk(plan)
		if paths != 1 || !slices.Equal(inSearch, c.search) || !slices.Equal(filters, c.filters) {
			t.Errorf("%s\n%d shortest paths, searched under %q, filters %q\nwant 1, %q, %q", c.query, paths, inSearch, filters, c.search, c.filters)
		}
	}
}
