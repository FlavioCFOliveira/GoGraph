package cypher_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// productEngine returns an engine over n nodes, half of them labelled P and the
// other half Q, with a property k in [0, 7), a property s that is a string on a
// third of them and absent on another, and n relationships. r draws the values.
func productEngine(t testing.TB, r *rand.Rand, n int, opts cypher.EngineOptions) *cypher.Engine { //nolint:gocritic // a test fixture; the options are read once
	t.Helper()
	eng := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), opts)
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	list := make([]string, 0, n)
	for i := range n {
		props := fmt.Sprintf("{i: %d, k: %d}", i, r.IntN(7))
		switch i % 3 {
		case 0:
			props = fmt.Sprintf("{i: %d, k: %d, s: 'v%d'}", i, r.IntN(7), r.IntN(3))
		case 1:
			props = fmt.Sprintf("{i: %d, k: %d, s: %d}", i, r.IntN(7), r.IntN(3))
		}
		list = append(list, fmt.Sprintf("(:%s %s)", [...]string{"P", "Q"}[i%2], props))
	}
	productRows(t, eng, "CREATE "+strings.Join(list, ", "), nil)
	for range n {
		productRows(t, eng, fmt.Sprintf("MATCH (a {i: %d}) MATCH (b {i: %d}) CREATE (a)-[:R {w: %d}]->(b)", r.IntN(n), r.IntN(n), r.IntN(4)), nil)
	}
	return eng
}

// productRows runs q and returns its rows, rendered, in order.
func productRows(t testing.TB, eng *cypher.Engine, q string, params map[string]any) []string {
	t.Helper()
	rows, err := tryProductRows(eng, q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return rows
}

func tryProductRows(eng *cypher.Engine, q string, params map[string]any) ([]string, error) {
	res, err := eng.RunAny(context.Background(), q, params)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var rows []string
	for res.Next() {
		cells := make([]string, len(res.Columns()))
		for i := range cells {
			cells[i] = res.ValueAt(i).String()
		}
		rows = append(rows, strings.Join(cells, "|"))
	}
	return rows, res.Err()
}

// productPlan renders the operator names of q's plan, children in brackets.
func productPlan(t testing.TB, eng *cypher.Engine, q string) string {
	t.Helper()
	res, err := eng.Run(context.Background(), "EXPLAIN "+q, map[string]expr.Value{})
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", q, err)
	}
	defer res.Close()
	var show func(n *exec.PlanNode) string
	show = func(n *exec.PlanNode) string {
		if len(n.Children) == 0 {
			return n.Name
		}
		kids := make([]string, len(n.Children))
		for i := range n.Children {
			kids[i] = show(&n.Children[i])
		}
		return n.Name + "[" + strings.Join(kids, " ") + "]"
	}
	return show(res.Plan())
}

// TestProductFilters_Plan pins where the filters of a product end up. A shape the
// pass must not touch keeps its single filter above the Apply.
func TestProductFilters_Plan(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := productEngine(t, env.Rand(), 12, cypher.EngineOptions{})
	const above = "Filter[Apply[AllNodesScan AllNodesScan]]"
	for _, c := range []struct{ where, want string }{
		{"id(a) = 1 AND id(b) = 2", "Apply[Filter[AllNodesScan] Filter[AllNodesScan]]"},
		{"id(a) = 1", "Apply[Filter[AllNodesScan] AllNodesScan]"},
		{"2 = id(b)", "Apply[AllNodesScan Filter[AllNodesScan]]"},
		{"a.k > 1 AND b.s IS NOT NULL", "Apply[Filter[AllNodesScan] Filter[AllNodesScan]]"},
		{"id(a) = 1 AND a.k <> b.k", "Filter[Apply[Filter[AllNodesScan] AllNodesScan]]"},
		{"a.k = b.k AND id(a) = 1", "Filter[Apply[Filter[AllNodesScan] AllNodesScan]]"}, // no join serves unlabelled arms
		// A conjunct that can raise, on either side of the AND, keeps everything.
		{"id(a) = 1 AND 1 / b.k = 1", above},
		{"1 / b.k = 1 AND id(a) = 1", above},
		{"id(a) = 1 AND toInteger(b.s) = 1", above},
		{"id(a) = 1 AND b.k IN [1, 2]", above},
		{"id(a) = 1 AND rand() < 0.5", above},
		{"id(a) = 1 OR id(b) = 2", above},
	} {
		got := productPlan(t, eng, "MATCH (a), (b) WHERE "+c.where+" RETURN id(a), id(b)")
		if !strings.Contains(got, c.want) || (c.want != above && strings.Count(got, "Filter") != strings.Count(c.want, "Filter")) {
			t.Errorf("WHERE %s: plan %s, want it to hold %s", c.where, got, c.want)
		}
	}
	// Three components: each filter reaches its own arm.
	got := productPlan(t, eng, "MATCH (a), (b), (c) WHERE id(c) = 1 AND id(a) = 2 AND id(b) = 3 RETURN id(a)")
	if want := "Apply[Apply[Filter[AllNodesScan] Filter[AllNodesScan]] Filter[AllNodesScan]]"; !strings.Contains(got, want) {
		t.Errorf("three components: plan %s, want it to hold %s", got, want)
	}
	// A value a WITH passes on is not known to be a node.
	got = productPlan(t, eng, "MATCH (n) WITH n.k AS a MATCH (b), (c) WHERE a = 1 AND id(b) = 2 RETURN id(b), id(c)")
	if strings.Contains(got, "Filter[AllNodesScan]") {
		t.Errorf("a projected variable: plan %s, want no filter in an arm", got)
	}
}

// TestProductFilters_KeepJoins requires a join over labelled arms to survive a
// single-arm conjunct next to it.
func TestProductFilters_KeepJoins(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := productEngine(t, env.Rand(), 400, cypher.EngineOptions{})
	got := productPlan(t, eng, "MATCH (a:P), (b:Q) WHERE a.k = b.k AND a.i < 9 RETURN a.i, b.i")
	if !strings.Contains(got, "HashJoin") {
		t.Errorf("plan %s, want a hash join", got)
	}
}

// TestProductFilters_SameRowsInOrder compares every WHERE with itself next to a
// conjunct that is always true but can raise, which keeps the filter above the
// product: same rows, same order, with and without indexes.
func TestProductFilters_SameRowsInOrder(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// The reorder peephole may drive a labelled product from either arm.
	eng := productEngine(t, env.Rand(), 20, cypher.EngineOptions{DisableJoinReorder: true})
	conjuncts := []string{
		"id(a) = $x", "id(b) = $y", "$y = id(b)", "id(a) <> id(b)", "id(a) < id(b)", "a.k = 3", "b.k = $k", "a.k >= $k", "b.k < 3",
		"a.k = b.k", "a.s = 'v1'", "b.s = 1", "a.s IS NULL", "b.s IS NOT NULL", "a.s > 1", "b.missing = 1", "a.k = null",
		"a <> b", "a = b", "a.k = a.s", "$n = 1", "b.k = 2.0", "$x = $x",
	}
	patterns := []string{
		"MATCH (a), (b)", "MATCH (a:P), (b:Q)", "MATCH (a:P), (b)", "MATCH (a)-[r]->(c), (b:P)", "MATCH (b), p = (a)-[*1..2]->(c)",
		"MATCH (c:Q) WITH c MATCH (a:P), (b:Q)", "OPTIONAL MATCH (a:P), (b:Q)", "MATCH (c {k: 1}), (a), (b)",
	}
	r := env.Rand()
	for _, indexed := range []bool{false, true} {
		if indexed {
			productRows(t, eng, "CREATE INDEX FOR (n:P) ON (n.k)", nil)
			productRows(t, eng, "CREATE INDEX FOR (n:Q) ON (n.k)", nil)
		}
		compared, nonEmpty, moved := 0, 0, 0
		for _, pattern := range patterns {
			for i := range conjuncts {
				where := make([]string, 1+r.IntN(3))
				where[0] = conjuncts[i]
				for j := 1; j < len(where); j++ {
					where[j] = conjuncts[r.IntN(len(conjuncts))]
				}
				params := map[string]any{"x": int64(r.IntN(20)), "y": int64(r.IntN(20)), "k": int64(r.IntN(7)), "n": nil}
				q := pattern + " WHERE " + strings.Join(where, " AND ")
				// The guard comes last, so that the first conjuncts still stop it.
				kept := q + " AND toInteger('1') = 1 RETURN id(a), id(b)"
				q += " RETURN id(a), id(b)"
				got, want := productRows(t, eng, q, params), productRows(t, eng, kept, params)
				if !slices.Equal(got, want) {
					t.Errorf("indexed %t: %s %v\n got %v\nwant %v", indexed, q, params, got, want)
				}
				compared++
				if len(got) > 0 {
					nonEmpty++
				}
				if productPlan(t, eng, q) != productPlan(t, eng, kept) {
					moved++
				}
			}
		}
		if nonEmpty < compared/4 || moved < compared/4 {
			t.Errorf("%d comparisons, %d with rows, %d with another plan: too few to prove anything", compared, nonEmpty, moved)
		}
		t.Logf("indexed %t: %d comparisons, %d with rows, %d with another plan", indexed, compared, nonEmpty, moved)
	}
}

// TestProductFilters_Errors requires a statement to fail, or not, exactly as the
// evaluation of the whole predicate above the product decides.
func TestProductFilters_Errors(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := productEngine(t, env.Rand(), 9, cypher.EngineOptions{})
	for _, c := range []struct {
		where string
		fails bool
	}{
		{"id(a) = -1 AND 1 / 0 = 1", false}, // false stops the AND
		{"1 / 0 = 1 AND id(a) = -1", false}, // on either side (rmp #3920)
		{"1 / 0 = 1 AND id(a) >= 0", true},
		{"a.missing = 1 AND 1 / 0 = 1", true}, // null does not
		{"id(b) = -1 AND a.k = 1 AND 1 / 0 = 1", false},
	} {
		_, err := tryProductRows(eng, "MATCH (a), (b) WHERE "+c.where+" RETURN id(a)", nil)
		if (err != nil) != c.fails {
			t.Errorf("WHERE %s: error %v, want one: %t", c.where, err, c.fails)
		}
	}
	// A parameter of another type than the property's constraint is compared, not
	// refused, as it was above the product.
	productRows(t, eng, "CREATE CONSTRAINT FOR (n:P) REQUIRE n.i IS UNIQUE", nil)
	if rows, err := tryProductRows(eng, "MATCH (a:P), (b:Q) WHERE a.i = $v AND id(b) = 1 RETURN id(a)", map[string]any{"v": "text"}); err != nil || len(rows) > 0 {
		t.Errorf("a string compared with an integer property: %d rows, error %v", len(rows), err)
	}
	if _, err := tryProductRows(eng, "MATCH (a), (b) WHERE id(a) = $gone AND id(b) = 1 RETURN id(a)", nil); err == nil {
		t.Error("a missing parameter is accepted")
	}
}

// TestProductFilters_Writes runs the idiom that creates a relationship between two
// nodes found by one MATCH, and a statement whose write changes what the WHERE
// reads.
func TestProductFilters_Writes(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := productEngine(t, env.Rand(), 8, cypher.EngineOptions{})
	productRows(t, eng, "MATCH (a), (b) WHERE a.i = 2 AND b.i = 5 CREATE (a)-[:New]->(b)", nil)
	if got := productRows(t, eng, "MATCH (a)-[:New]->(b) RETURN a.i, b.i", nil); !slices.Equal(got, []string{"2|5"}) {
		t.Errorf("created %v, want 2|5", got)
	}
	// Every pair is matched before any SET is seen: 1 row for a, 7 for b.
	got := productRows(t, eng, "MATCH (a), (b) WHERE a.i = 0 AND b.i <> 0 SET a.i = 99, b.i = 0 RETURN count(*)", nil)
	if !slices.Equal(got, []string{"7"}) {
		t.Errorf("matched %v rows, want 7", got)
	}
}

// BenchmarkProductFilters measures the endpoints of a pair found by one MATCH and
// by two, which must cost about the same.
func BenchmarkProductFilters(b *testing.B) {
	env := testfw.Begin(b)
	eng := productEngine(b, env.Rand(), 800, cypher.EngineOptions{})
	params := map[string]any{"s": int64(700), "d": int64(300)}
	for _, form := range []struct{ name, query string }{
		{"one MATCH", "MATCH (a), (b) WHERE id(a) = $s AND id(b) = $d RETURN id(a), id(b)"},
		{"two MATCH", "MATCH (a) WHERE id(a) = $s MATCH (b) WHERE id(b) = $d RETURN id(a), id(b)"},
	} {
		b.Run(form.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if rows := productRows(b, eng, form.query, params); len(rows) != 1 {
					b.Fatalf("%d rows, want 1", len(rows))
				}
			}
		})
	}
}
