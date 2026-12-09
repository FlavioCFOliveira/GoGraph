package cypher_test

// order_by_collapse_3313_3314_test.go — regression gate for rmp #3313 and
// #3314: the ORDER BY of a DISTINCT or aggregating RETURN / WITH.
//
//   - #3314: a sort key may reuse a projected expression inside a larger
//     expression (openCypher TCK ReturnOrderBy6 [3], WithOrderBy2 [23] / [24]);
//     such a key must sort by its value, in every expression form.
//   - #3313: a key that reads a variable the projection removed must raise
//     UndefinedVariable (TCK ReturnOrderBy2 [13], ReturnOrderBy6 [4]) — for WITH
//     DISTINCT as for RETURN DISTINCT, and also when another part of the key is
//     a projected expression.
//
// The graph is ob3312Graph: :A nodes created in the order b, a, c with n = 1,
// 2, 0, so the scan order b,a,c differs from both directions of a key
// monotone in a.n (ASC c,b,a; DESC a,b,c).

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// ob3314Run runs q and returns column col of every row joined by ",", or the
// error raised at compile or run time.
func ob3314Run(eng *cypher.Engine, q, col string) (string, error) {
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		return "", err
	}
	defer res.Close()
	var rows []string
	for res.Next() {
		rows = append(rows, fmt.Sprint(res.Record()[col]))
	}
	return strings.Join(rows, ","), res.Err()
}

func TestOrderByProjectedExprInsideKey_3314(t *testing.T) {
	t.Parallel()
	eng := ob3312Graph(t)
	const (
		up   = `"c","b","a"` // ascending a.n
		down = `"a","b","c"` // descending a.n
	)
	// Each key is monotone in a.n; asc is the order of ORDER BY <key> ASC, and
	// ORDER BY <key> DESC is its reverse.
	keys := []struct {
		name, key, asc string
		agg            bool // the key calls an aggregate: aggregating forms only
	}{
		{"whole_expression", `a.n`, up, false},
		{"binary", `a.n + 0`, up, false},
		{"unary_minus", `-a.n`, down, false},
		{"simple_case", `CASE a.n WHEN 0 THEN 10 WHEN 1 THEN 11 ELSE 12 END`, up, false},
		{"searched_case", `CASE WHEN a.n > 0 THEN a.n ELSE -1 END`, up, false},
		{"list_subscript", `[a.n][0]`, up, false},
		{"map_literal", `{v: a.n}.v`, up, false},
		{"comprehension_projection", `[y IN [1] | a.n][0]`, up, false},
		{"comprehension_predicate", `size([y IN [1, 2, 3] WHERE y <= a.n])`, up, false},
		{"reduce", `reduce(s = 0, y IN [1] | s + a.n)`, up, false},
		{"function_argument", `toString(a.n)`, up, false},
		// The local a shadows the outer one in the body: there a.n is the
		// map's n = 10 - outer a.n, not the projected expression.
		{"shadowed_local", `[a IN [{n: 10 - a.n}] | a.n][0]`, down, false},
		// The local n has the name of the column a.n is projected as; the
		// column reference must not be captured by it.
		{"local_named_like_column", `[n IN [5] | n - a.n][0]`, down, false},
		{"aggregate_inside", `a.n + count(*)`, up, true},
	}
	forms := []struct {
		name, head, tail string
		agg              bool
	}{
		{"return_aggregation", `MATCH (a:A) RETURN a.k AS r, a.n AS n, count(*) AS c ORDER BY `, ``, true},
		{"with_aggregation", `MATCH (a:A) WITH a.k AS r, a.n AS n, count(*) AS c ORDER BY `, ` RETURN r`, true},
		{"return_distinct", `MATCH (a:A) RETURN DISTINCT a.k AS r, a.n AS n ORDER BY `, ``, false},
		{"with_distinct", `MATCH (a:A) WITH DISTINCT a.k AS r, a.n AS n ORDER BY `, ` RETURN r`, false},
	}
	for _, f := range forms {
		for _, k := range keys {
			if k.agg && !f.agg {
				continue
			}
			for _, desc := range []bool{false, true} {
				dir, want := " ASC", k.asc
				if desc {
					dir, want = " DESC", reverseRows(k.asc)
				}
				q := f.head + k.key + dir + f.tail
				t.Run(f.name+"/"+k.name+strings.ToLower(dir), func(t *testing.T) {
					t.Parallel()
					got, err := ob3314Run(eng, q, "r")
					if err != nil {
						t.Fatalf("%s: %v", q, err)
					}
					if got != want {
						t.Fatalf("%s:\n got %s\nwant %s", q, got, want)
					}
				})
			}
		}
	}
}

// reverseRows reverses a ","-joined row list.
func reverseRows(rows string) string {
	parts := strings.Split(rows, ",")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ",")
}

func TestOrderByProjectedExprInsideKeyMisc_3314(t *testing.T) {
	t.Parallel()
	eng := ob3312Graph(t)
	cases := []struct{ name, q, col, want string }{
		// The rmp #3314 reproduction, ties broken by r.
		{"repro_asc", `MATCH (a:A) RETURN a.k AS r, count(*) AS c ORDER BY CASE a.k WHEN 'b' THEN 0 ELSE 1 END, r DESC`, "r", `"b","c","a"`},
		{"repro_desc", `MATCH (a:A) RETURN a.k AS r, count(*) AS c ORDER BY CASE a.k WHEN 'b' THEN 0 ELSE 1 END DESC, r`, "r", `"a","c","b"`},
		// Quantifier: true only for b.
		{"quantifier_asc", `MATCH (a:A) WITH DISTINCT a.k AS r, a.n AS n ORDER BY any(y IN [a.n] WHERE y = 1), r DESC RETURN r`, "r", `"c","a","b"`},
		{"quantifier_desc", `MATCH (a:A) RETURN a.k AS r, a.n AS n, count(*) AS c ORDER BY any(y IN [a.n] WHERE y = 1) DESC, r DESC`, "r", `"b","c","a"`},
		// An unaliased projected expression is its own column.
		{"unaliased_asc", `MATCH (a:A) RETURN DISTINCT a.k, a.n ORDER BY a.n + 0`, "a.k", `"c","b","a"`},
		{"unaliased_desc", `MATCH (a:A) RETURN a.k, a.n, count(*) ORDER BY [a.n][0] DESC`, "a.k", `"a","b","c"`},
		// A projected aggregate reused in a key (ReturnOrderBy6 [3] shape).
		{"aggregate_asc", `MATCH (a:A)<-[:R]-(x) RETURN a.k AS r, a.n AS n, count(x) AS c ORDER BY -count(x) * 10 - a.n`, "r", `"a","b"`},
		{"aggregate_desc", `MATCH (a:A)<-[:R]-(x) WITH a.k AS r, a.n AS n, count(x) AS c ORDER BY count(x) * 10 + a.n DESC RETURN r`, "r", `"a","b"`},
		// Rejected before rmp #3314 although a.k is projected: 1 for a, 0 else.
		{"distinct_comprehension_projected", `MATCH (a:A) RETURN DISTINCT a.k AS r ORDER BY size([y IN [1,2] WHERE a.k = 'a']) DESC, r DESC`, "r", `"a","c","b"`},
		// A variable projected under an alias is that alias's column.
		{"aliased_entity", `MATCH (a:A) WITH DISTINCT a AS z ORDER BY a.n DESC RETURN z.k AS r`, "r", `"a","b","c"`},
		// Controls: keys that read only projected names, the projected
		// expression itself, or (without DISTINCT) any pre-projection variable.
		{"control_alias", `MATCH (a:A) WITH DISTINCT a.k AS r ORDER BY r DESC RETURN r`, "r", `"c","b","a"`},
		{"control_with_distinct_expr", `MATCH (a:A) WITH DISTINCT a.k AS r ORDER BY a.k DESC RETURN r`, "r", `"c","b","a"`},
		{"control_entity", `MATCH (a:A) WITH DISTINCT a ORDER BY a.n DESC RETURN a.k AS r`, "r", `"a","b","c"`},
		{"control_non_distinct", `MATCH (a:A) WITH a.k AS r ORDER BY a.n + 0 DESC RETURN r`, "r", `"a","b","c"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ob3314Run(eng, tc.q, tc.col)
			if err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			if got != tc.want {
				t.Fatalf("%s:\n got %s\nwant %s", tc.q, got, tc.want)
			}
		})
	}
}

func TestOrderByRemovedVarAfterCollapseRejected_3313(t *testing.T) {
	t.Parallel()
	eng := ob3312Graph(t)
	const m = `MATCH (a:A) `
	// a is neither projected nor inside a projected expression in what is
	// left of the key, so DISTINCT or aggregation has removed it.
	cases := []struct{ name, q string }{
		{"with_distinct_repro", m + `WITH DISTINCT a.k AS r ORDER BY id(a) DESC RETURN r`},
		{"with_distinct_property", m + `WITH DISTINCT a.k AS r ORDER BY a.n RETURN r`},
		{"with_distinct_variable", m + `WITH DISTINCT a.k AS r ORDER BY a RETURN r`},
		{"with_distinct_partial_match", m + `WITH DISTINCT a.k AS r ORDER BY a.k + id(a) RETURN r`},
		{"with_distinct_case", m + `WITH DISTINCT a.k AS r ORDER BY CASE a.n WHEN 1 THEN 0 END RETURN r`},
		{"with_distinct_comprehension", m + `WITH DISTINCT a.k AS r ORDER BY size([y IN [1] WHERE y = a.n]) RETURN r`},
		{"with_distinct_star_tail", m + `WITH DISTINCT a.k AS r ORDER BY a.n DESC LIMIT 1 RETURN *`},
		{"return_distinct_partial_match", m + `RETURN DISTINCT a.k AS r ORDER BY a.k + id(a)`},
		{"return_distinct_case_partial_match", m + `RETURN DISTINCT a.k AS r ORDER BY CASE a.k WHEN 'b' THEN a.n END`},
		{"return_aggregation_case", m + `RETURN a.k AS r, count(*) AS c ORDER BY CASE a.n WHEN 1 THEN 0 END`},
		{"with_aggregation_subscript", m + `WITH a.k AS r, count(*) AS c ORDER BY [a.n][0] RETURN r`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ob3314Run(eng, tc.q, "r")
			if err == nil {
				t.Fatalf("%s: accepted with rows %s, want UndefinedVariable", tc.q, got)
			}
			if !strings.Contains(err.Error(), "UndefinedVariable") || !strings.Contains(err.Error(), `"a"`) {
				t.Fatalf("%s: error %v, want UndefinedVariable for \"a\"", tc.q, err)
			}
		})
	}
}
