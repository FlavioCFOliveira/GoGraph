package ir_test

// order_by_projected_column_3314_test.go — plan-shape regression for rmp
// #3314: after a DISTINCT or aggregating RETURN / WITH, every part of a sort
// key that is a projected expression must read the projection's column, in
// every expression form, and the translation must leave the AST untouched. The
// runtime behaviour is pinned in cypher/order_by_collapse_3313_3314_test.go.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// firstSortItem returns the first sort item of the first Sort or Top in a
// pre-order walk of plan.
func firstSortItem(t *testing.T, plan ir.LogicalPlan) ir.SortItem {
	t.Helper()
	var items []ir.SortItem
	var walk func(p ir.LogicalPlan)
	walk = func(p ir.LogicalPlan) {
		if p == nil || items != nil {
			return
		}
		switch s := p.(type) {
		case *ir.Sort:
			items = s.SortItems
			return
		case *ir.Top:
			items = s.SortItems
			return
		}
		for _, c := range p.Children() {
			walk(c)
		}
	}
	walk(plan)
	if len(items) == 0 {
		t.Fatal("plan has no Sort or Top")
	}
	return items[0]
}

// freeNames returns the variable names e reads, local ones included.
func freeNames(e ast.Expression) map[string]bool {
	out := map[string]bool{}
	for n := range ast.Walk(e) {
		if v, ok := n.(*ast.Variable); ok {
			out[v.Name] = true
		}
	}
	return out
}

func TestOrderByProjectedColumn_3314(t *testing.T) {
	t.Parallel()
	heads := []struct{ name, head, tail string }{
		{"return_aggregation", `MATCH (a) RETURN a.k AS r, count(*) AS c ORDER BY `, ``},
		{"with_aggregation", `MATCH (a) WITH a.k AS r, count(*) AS c ORDER BY `, ` RETURN r`},
		{"return_distinct", `MATCH (a) RETURN DISTINCT a.k AS r ORDER BY `, ``},
		{"with_distinct", `MATCH (a) WITH DISTINCT a.k AS r ORDER BY `, ` RETURN r`},
	}
	// Every key reads a only through the projected a.k.
	keys := []struct{ name, key string }{
		{"binary", `a.k + 'x'`},
		{"unary", `NOT a.k`},
		{"case", `CASE a.k WHEN 'b' THEN 0 ELSE 1 END`},
		{"searched_case", `CASE WHEN a.k = 'b' THEN 0 END`},
		{"list", `[a.k][0]`},
		{"map", `{v: a.k}.v`},
		{"slice", `[a.k][0..1]`},
		{"label_predicate", `a.k:L`},
		{"comprehension", `[y IN [1] WHERE y = a.k | a.k]`},
		{"quantifier", `any(y IN [1] WHERE a.k = y)`},
		{"reduce", `reduce(s = '', y IN [1] | s + a.k)`},
		{"map_projection", `r {.x, v: a.k}`},
		{"pattern_comprehension", `[(m)-->(o) WHERE o.k = a.k | a.k]`},
	}
	for _, h := range heads {
		for _, k := range keys {
			t.Run(h.name+"/"+k.name, func(t *testing.T) {
				t.Parallel()
				q := h.head + k.key + h.tail
				tree, err := parser.Parse(q)
				if err != nil {
					t.Fatalf("parse %q: %v", q, err)
				}
				var sortKey *ast.SortItem
				for n := range ast.Walk(tree) {
					var p *ast.Projection
					switch c := n.(type) {
					case *ast.Return:
						p = c.Projection
					case *ast.With:
						p = c.Projection
					}
					if p != nil && len(p.OrderBy) > 0 {
						sortKey = p.OrderBy[0]
						break
					}
				}
				if sortKey == nil {
					t.Fatalf("%q: no sort item in the AST", q)
				}
				before, beforeText := sortKey.Expr, sortKey.Expr.String()
				plan, err := ir.FromAST(tree)
				if err != nil {
					t.Fatalf("translate %q: %v", q, err)
				}
				got := firstSortItem(t, plan).Expr
				names := freeNames(got)
				if names["a"] || !names["r"] {
					t.Fatalf("%q: planned key %s reads %v, want r and not a", q, got, names)
				}
				if sortKey.Expr != before || sortKey.Expr.String() != beforeText {
					t.Fatalf("%q: translation mutated the AST sort key to %s", q, sortKey.Expr)
				}
			})
		}
	}
}

func TestOrderByProjectedColumnScopes_3314(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, q string
		reads   []string // must be read by the planned key
		absent  []string // must not be read by the planned key
	}{
		// The local a shadows the outer a in the body: only the source's a.k
		// is the projected expression.
		{"shadowed_local", `MATCH (a) RETURN DISTINCT a.k AS r ORDER BY [a IN [a.k] | a.k][0]`, []string{"r", "a"}, nil},
		// The local r carries the name of the column a.k is projected as: it
		// is renamed so the column reference is not captured.
		{"local_named_like_column", `MATCH (a) WITH a.k AS r, count(*) AS c ORDER BY [r IN [1] | r + a.k][0] RETURN r`, []string{"r"}, []string{"a"}},
		// An entity projected under an alias is read through the alias.
		{"aliased_entity", `MATCH (a) WITH DISTINCT a AS z ORDER BY a.k RETURN z`, []string{"z"}, []string{"a"}},
		// A projected aggregate inside a larger key (ReturnOrderBy6 [3]).
		{"aggregate", `MATCH (a)--(b) RETURN a.k AS r, count(b.k) AS c ORDER BY a.k + count(b.k)`, []string{"r", "c"}, []string{"a", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := firstSortItem(t, planFor(t, tc.q)).Expr
			names := freeNames(got)
			for _, n := range tc.reads {
				if !names[n] {
					t.Errorf("%q: planned key %s does not read %s", tc.q, got, n)
				}
			}
			for _, n := range tc.absent {
				if names[n] {
					t.Errorf("%q: planned key %s reads %s", tc.q, got, n)
				}
			}
		})
	}
}
