package cypher_test

// order_by_scoped_key_3312_test.go — regression gate for rmp #3312: an ORDER BY
// key built from a list comprehension, quantifier, reduce, pattern
// comprehension, map projection or EXISTS / COUNT / COLLECT subquery that reads
// a variable the projection does not output must sort by that key (openCypher
// TCK ReturnOrderBy2 [1]); after DISTINCT or aggregation such a key must raise
// UndefinedVariable (ReturnOrderBy2 [13], ReturnOrderBy6 [4]), while names the
// key binds itself stay legal, a pattern's reuse of a removed name included.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ob3312Graph builds three :A nodes, created in the order b, a, c so that the
// scan order differs from both sort directions of every key below: a has two
// incoming :R edges (n:2), b one (n:1), c none (n:0).
func ob3312Graph(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	res, err := eng.RunAny(context.Background(),
		`CREATE (b:A {k:'b', n:1}), (a:A {k:'a', n:2}), (c:A {k:'c', n:0}),
		        (x1:C {n:1})-[:R]->(a), (x2:C {n:2})-[:R]->(a), (x3:C {n:3})-[:R]->(b)`, nil)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		t.Fatalf("setup: %v", err)
	}
	_ = res.Close() // setup result fully drained; Close carries no error of interest
	return eng
}

// ob3312Run runs q and returns column r of every row joined by ",", or the
// error raised at compile or run time.
func ob3312Run(eng *cypher.Engine, q string) (string, error) {
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		return "", err
	}
	defer res.Close()
	var rows []string
	for res.Next() {
		rows = append(rows, fmt.Sprint(res.Record()["r"]))
	}
	return strings.Join(rows, ","), res.Err()
}

func TestOrderByScopedKeyUnprojectedVar_3312(t *testing.T) {
	t.Parallel()
	eng := ob3312Graph(t)
	const m = `MATCH (a:A) `
	// Every key below equals a.n (a:2, b:1, c:0) unless noted, so ASC is c,b,a
	// and DESC is a,b,c; the scan order is b,a,c.
	cases := []struct{ name, q, want string }{
		{"repro_asc", m + `RETURN a.k AS r ORDER BY size([y IN [1,2] WHERE a.k = 'a']), r`, `"b","c","a"`},
		{"repro_desc", m + `RETURN a.k AS r ORDER BY size([y IN [1,2] WHERE a.k = 'a']) DESC, r DESC`, `"a","c","b"`},
		{"comprehension_asc", m + `RETURN a.k AS r ORDER BY size([y IN [1,2,3] WHERE y <= a.n])`, `"c","b","a"`},
		{"comprehension_desc", m + `RETURN a.k AS r ORDER BY size([y IN [1,2,3] WHERE y <= a.n]) DESC`, `"a","b","c"`},
		// -a.n: the reverse order.
		{"comprehension_projection_asc", m + `RETURN a.k AS r ORDER BY [y IN [1] | -a.n][0]`, `"a","b","c"`},
		{"comprehension_projection_desc", m + `RETURN a.k AS r ORDER BY [y IN [1] | -a.n][0] DESC`, `"c","b","a"`},
		// any(): true only for b; ties broken by r.
		{"quantifier_asc", m + `RETURN a.k AS r ORDER BY any(y IN [a.n] WHERE y = 1), r`, `"a","c","b"`},
		{"quantifier_desc", m + `RETURN a.k AS r ORDER BY any(y IN [a.n] WHERE y = 1) DESC, r`, `"b","a","c"`},
		{"reduce_asc", m + `RETURN a.k AS r ORDER BY reduce(s = 0, y IN [1,2] | s + a.n)`, `"c","b","a"`},
		{"reduce_desc", m + `RETURN a.k AS r ORDER BY reduce(s = 0, y IN [1,2] | s + a.n) DESC`, `"a","b","c"`},
		{"count_subquery_asc", m + `RETURN a.k AS r ORDER BY COUNT { (a)<-[:R]-() }`, `"c","b","a"`},
		{"count_subquery_desc", m + `RETURN a.k AS r ORDER BY COUNT { (a)<-[:R]-() } DESC`, `"a","b","c"`},
		{"pattern_comprehension_asc", m + `RETURN a.k AS r ORDER BY size([(a)<-[:R]-(x) | x.n])`, `"c","b","a"`},
		{"pattern_comprehension_desc", m + `RETURN a.k AS r ORDER BY size([(a)<-[:R]-(x) | x.n]) DESC`, `"a","b","c"`},
		{"exists_subquery", m + `RETURN a.k AS r ORDER BY EXISTS { (a)<-[:R]-(:C {n: 3}) } DESC, r`, `"b","a","c"`},
		{"collect_subquery", m + `RETURN a.k AS r ORDER BY size(COLLECT { MATCH (a)<-[:R]-(x) RETURN x }) DESC`, `"a","b","c"`},
		{"map_projection", m + `RETURN a.k AS r ORDER BY a {.n}.n`, `"c","b","a"`},
		// A comprehension variable that shadows an outer, unprojected y.
		{"shadowed_outer_name", m + `WITH a, 10 AS y RETURN a.k AS r ORDER BY size([y IN [1,2,3] WHERE y <= a.n])`, `"c","b","a"`},
		{"skip_limit", m + `RETURN a.k AS r ORDER BY COUNT { (a)<-[:R]-() } DESC SKIP 1 LIMIT 1`, `"b"`},
		{"limit_top", m + `RETURN a.k AS r ORDER BY reduce(s = 0, y IN [1] | s + a.n) LIMIT 1`, `"c"`},
		{"skip", m + `RETURN a.k AS r ORDER BY any(y IN [a.n] WHERE y = 1) DESC, r SKIP 1 LIMIT 1`, `"a"`},
		// WITH … ORDER BY shares the passthrough.
		{"with_order_by", m + `WITH a.k AS r ORDER BY size([y IN [1,2,3] WHERE y <= a.n]) DESC RETURN r`, `"a","b","c"`},
		// Controls: a plain property key and a projected variable.
		{"control_plain_property", m + `RETURN a.k AS r ORDER BY a.n DESC`, `"a","b","c"`},
		{"control_projected", m + `RETURN a, a.k AS r ORDER BY COUNT { (a)<-[:R]-() }`, `"c","b","a"`},
		// DISTINCT and aggregation keep the key legal when its outer variable is
		// projected, and names the key binds itself (y, x) are not outer names.
		{"distinct_projected_comprehension", m + `RETURN DISTINCT a, a.k AS r ORDER BY size([y IN [1,2,3] WHERE y <= a.n]) DESC`, `"a","b","c"`},
		{"distinct_projected_pattern_comprehension", m + `RETURN DISTINCT a, a.k AS r ORDER BY size([(a)<-[:R]-(x) | x])`, `"c","b","a"`},
		{"distinct_projected_count_local_var", m + `RETURN DISTINCT a, a.k AS r ORDER BY COUNT { (a)<-[:R]-(x) WHERE x.n > 0 } DESC`, `"a","b","c"`},
		{"aggregation_projected_count", m + `RETURN a, a.k AS r, count(*) AS cnt ORDER BY COUNT { (a)<-[:R]-() }`, `"c","b","a"`},
		{"aggregation_projected_comprehension", m + `RETURN a, a.k AS r, count(*) AS cnt ORDER BY size([y IN [1,2,3] WHERE y <= a.n]) DESC`, `"a","b","c"`},
		{"with_aggregation_projected_count", m + `WITH a, a.k AS r, count(*) AS cnt ORDER BY COUNT { (a)<-[:R]-() } DESC RETURN r`, `"a","b","c"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ob3312Run(eng, tc.q)
			if err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			if got != tc.want {
				t.Fatalf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
			}
		})
	}
}

func TestOrderByScopedKeyRemovedVarRejected_3312(t *testing.T) {
	t.Parallel()
	eng := ob3312Graph(t)
	const m = `MATCH (a:A) `
	// a is neither projected nor inside a projected expression, so DISTINCT or
	// aggregation has removed it.
	cases := []struct{ name, q string }{
		// a.n, not the projected a.k: a projected expression may be reused
		// inside a key (ReturnOrderBy6 [3], rmp #3314).
		{"distinct_comprehension", m + `RETURN DISTINCT a.k AS r ORDER BY size([y IN [1,2] WHERE a.n = y])`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ob3312Run(eng, tc.q)
			if err == nil {
				t.Fatalf("%s: accepted with rows %s, want UndefinedVariable", tc.q, got)
			}
			if !strings.Contains(err.Error(), "UndefinedVariable") || !strings.Contains(err.Error(), `"a"`) {
				t.Fatalf("%s: error %v, want UndefinedVariable for \"a\"", tc.q, err)
			}
		})
	}
}

// DISTINCT and aggregation remove a, so a pattern in the sort key that names it binds a
// new variable, as after WITH (rmp #3851; Neo4j 5.26 accepts every form). The key does
// not depend on the row, so the tie order is free: r sorts second. The last rows show
// the value of the key: the graph holds 3 relationships.
func TestOrderByScopedKeyRemovedVarIsNew_3312(t *testing.T) {
	t.Parallel()
	eng := ob3312Graph(t)
	const m = `MATCH (a:A) `
	const byKey = `"a","b","c"`
	cases := []struct{ name, q, want string }{
		{"distinct_count_subquery", m + `RETURN DISTINCT a.k AS r ORDER BY COUNT { (a)<-[:R]-() }, r`, byKey},
		{"distinct_exists_subquery", m + `RETURN DISTINCT a.k AS r ORDER BY EXISTS { (a)<-[:R]-() }, r`, byKey},
		{"distinct_pattern_comprehension", m + `RETURN DISTINCT a.k AS r ORDER BY size([(a)<-[:R]-(x) | x]), r`, byKey},
		{"distinct_reduce", m + `RETURN DISTINCT a.k AS r ORDER BY reduce(s = 0, y IN [1] | s + COUNT { (a)<-[:R]-() }), r`, byKey},
		{"aggregation_count_subquery", m + `RETURN count(*) AS r ORDER BY COUNT { (a)<-[:R]-() }`, `3`},
		{"aggregation_grouped_count_subquery", m + `RETURN a.k AS r, count(*) AS cnt ORDER BY COUNT { (a)<-[:R]-() }, r`, byKey},
		{"aggregation_collect_subquery", m + `RETURN count(*) AS r ORDER BY size(COLLECT { MATCH (a)<-[:R]-(x) RETURN x })`, `3`},
		{"with_aggregation_count_subquery", m + `WITH a.k AS r, count(*) AS cnt ORDER BY COUNT { (a)<-[:R]-() }, r RETURN r`, byKey},
		{"value_count", m + `RETURN DISTINCT a.k AS r ORDER BY CASE WHEN COUNT { (a)<-[:R]-() } = 3 THEN r END DESC`, `"c","b","a"`},
		{"value_comprehension", m + `RETURN DISTINCT a.k AS r ORDER BY CASE WHEN size([(a)<-[:R]-(x) | x]) = 3 THEN r END DESC`, `"c","b","a"`},
		{"value_grouped_count", m + `RETURN a.k AS r, count(*) AS cnt ORDER BY CASE WHEN COUNT { (a)<-[:R]-() } = 3 THEN r END DESC`, `"c","b","a"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ob3312Run(eng, tc.q)
			if err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			if got != tc.want {
				t.Fatalf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
			}
		})
	}
}
