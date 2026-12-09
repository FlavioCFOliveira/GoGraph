package ir_test

// order_by_scoped_passthrough_3312_test.go — plan-shape regression for rmp
// #3312: an ORDER BY key that reads a pre-projection variable through a
// comprehension, quantifier, reduce, pattern comprehension, map projection or
// EXISTS / COUNT / COLLECT subquery must carry that variable past the RETURN
// projection as a hidden passthrough, and must not carry a name the key binds
// locally. The runtime behaviour is pinned in
// cypher/order_by_scoped_key_3312_test.go.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// hiddenItems returns the names of the Hidden items of the first Projection in
// a pre-order walk of plan.
func hiddenItems(plan ir.LogicalPlan) []string {
	var proj *ir.Projection
	var walk func(p ir.LogicalPlan)
	walk = func(p ir.LogicalPlan) {
		if p == nil || proj != nil {
			return
		}
		if pr, ok := p.(*ir.Projection); ok {
			proj = pr
			return
		}
		for _, c := range p.Children() {
			walk(c)
		}
	}
	walk(plan)
	if proj == nil {
		return nil
	}
	var out []string
	for _, it := range proj.Items {
		if it.Hidden {
			out = append(out, it.Name)
		}
	}
	return out
}

func TestOrderByScopedKeyPassthrough_3312(t *testing.T) {
	t.Parallel()
	// a, y and c are all bound before the RETURN; the RETURN projects none.
	const head = `MATCH (a), (y), (c) RETURN 1 AS one ORDER BY `
	cases := []struct {
		name, key string
		want      []string
	}{
		{"list_comprehension", `size([z IN [1] WHERE a.k = z])`, []string{"a"}},
		{"comprehension_projection", `[z IN [1] | a.k][0]`, []string{"a"}},
		{"comprehension_source", `size([z IN a.xs | z])`, []string{"a"}},
		{"quantifier", `any(z IN [1] WHERE a.k = z)`, []string{"a"}},
		{"reduce", `reduce(s = 0, z IN [1] | s + a.k)`, []string{"a"}},
		{"pattern_comprehension", `size([(a)-->(n) | n])`, []string{"a"}},
		{"pattern_comprehension_outer_endpoint", `size([(a)-->(c) | 1])`, []string{"a", "c"}},
		{"count_subquery", `COUNT { (a)-->() }`, []string{"a"}},
		{"exists_subquery", `EXISTS { (a)-->(n) WHERE n.k = 1 }`, []string{"a"}},
		{"collect_subquery", `size(COLLECT { MATCH (a)-->(n) RETURN n })`, []string{"a"}},
		{"map_projection", `a {.k}.k`, []string{"a"}},
		// A name the key binds itself is local: the outer y and c are not read.
		{"comprehension_shadows_outer", `size([y IN [1] WHERE y = a.k])`, []string{"a"}},
		{"reduce_shadows_outer", `reduce(c = 0, y IN [1] | c + y)`, nil},
		{"nested_scope_restored", `size([y IN [1] | y]) + y.k`, []string{"y"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := hiddenItems(planFor(t, head+tc.key))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ORDER BY %s: hidden passthrough = %v, want %v", tc.key, got, tc.want)
			}
		})
	}
}
