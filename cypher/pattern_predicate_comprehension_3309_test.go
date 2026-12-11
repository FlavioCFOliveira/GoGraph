package cypher_test

// pattern_predicate_comprehension_3309_test.go — regression gate for rmp #3309:
// a relationship pattern used as a predicate in the WHERE of a list
// comprehension, a quantifier (any/all/none/single) or a pattern comprehension
// must be accepted in RETURN, WITH, ORDER BY and SET, and must filter by the
// existence of the pattern for the current element.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// pp3309Graph builds (c1:C {n:1})-[:R]->(a:A {k:'a'}),
// (c2:C {n:2})-[:R]->(a), (c3:C {n:3})-[:R]->(b:A {k:'b'}).
func pp3309Graph(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	res, err := eng.RunAny(context.Background(),
		`CREATE (a:A {k:'a'}), (b:A {k:'b'}),
		        (c1:C {n:1}), (c2:C {n:2}), (c3:C {n:3}),
		        (c1)-[:R]->(a), (c2)-[:R]->(a), (c3)-[:R]->(b)`, nil)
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

// pp3309Rows runs q and renders every row's column r as fmt.Sprint, joined by "; ".
func pp3309Rows(t *testing.T, eng *cypher.Engine, q string) string {
	t.Helper()
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer res.Close()
	var rows []string
	for res.Next() {
		rows = append(rows, fmt.Sprint(res.Record()["r"]))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return strings.Join(rows, "; ")
}

func TestPatternPredicateInComprehension_3309(t *testing.T) {
	t.Parallel()
	// cs is the C nodes ordered by n; the A nodes are visited in k order.
	const cs = `MATCH (x:C) WITH x ORDER BY x.n WITH collect(x) AS cs `
	cases := []struct{ name, q, want string }{
		{"repro_return_size",
			`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A {k:'a'}) RETURN size([y IN cs WHERE (y)-[:R]->(a)]) AS r`,
			"2"},
		{"return_projection",
			cs + `MATCH (a:A) WITH cs, a ORDER BY a.k RETURN [y IN cs WHERE (y)-[:R]->(a) | y.n] AS r`,
			"[1, 2]; [3]"},
		{"with_projection",
			cs + `MATCH (a:A) WITH cs, a ORDER BY a.k WITH [y IN cs WHERE (y)-[:R]->(a) | y.n] AS r RETURN r`,
			"[1, 2]; [3]"},
		{"incoming_direction",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE (a)<-[:R]-(y) | y.n] AS r`,
			"[1, 2]"},
		{"wrong_direction_matches_nothing",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE (y)<-[:R]-(a) | y.n] AS r`,
			"[]"},
		{"not",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE NOT (y)-[:R]->(a) | y.n] AS r`,
			"[3]"},
		{"and",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE (y)-[:R]->(a) AND y.n > 1 | y.n] AS r`,
			"[2]"},
		{"or",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE (y)-[:R]->(a) OR y.n = 3 | y.n] AS r`,
			"[1, 2, 3]"},
		{"xor",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE (y)-[:R]->(a) XOR y.n = 2 | y.n] AS r`,
			"[1]"},
		{"any",
			cs + `MATCH (a:A) WITH cs, a ORDER BY a.k RETURN any(y IN cs WHERE (y)-[:R]->(a)) AS r`,
			"true; true"},
		{"all",
			cs + `MATCH (a:A) WITH cs, a ORDER BY a.k RETURN all(y IN cs WHERE (y)-[:R]->(a) OR y.n = 3) AS r`,
			"true; false"},
		{"none",
			cs + `MATCH (a:A) WITH cs, a ORDER BY a.k RETURN none(y IN cs WHERE (y)-[:R]->(a) AND y.n = 1) AS r`,
			"false; true"},
		{"single_in_with",
			cs + `MATCH (a:A) WITH cs, a ORDER BY a.k WITH single(y IN cs WHERE (y)-[:R]->(a)) AS r RETURN r`,
			"false; true"},
		// ORDER BY keys read projected variables: a RETURN sort key over a
		// non-projected variable inside a comprehension is a separate defect
		// that does not involve pattern predicates (reported on #3309).
		{"return_order_by_desc",
			cs + `MATCH (a:A) RETURN cs, a, a.k AS r ORDER BY size([y IN cs WHERE (y)-[:R]->(a)]) DESC`,
			`"a"; "b"`},
		{"return_order_by_asc",
			cs + `MATCH (a:A) RETURN cs, a, a.k AS r ORDER BY size([y IN cs WHERE (y)-[:R]->(a)])`,
			`"b"; "a"`},
		{"with_order_by_desc",
			cs + `MATCH (a:A) WITH cs, a ORDER BY size([y IN cs WHERE (y)-[:R]->(a)]) DESC RETURN a.k AS r`,
			`"a"; "b"`},
		{"with_order_by_asc",
			cs + `MATCH (a:A) WITH cs, a ORDER BY any(y IN cs WHERE (y)-[:R]->(a) AND y.n = 1) RETURN a.k AS r`,
			`"b"; "a"`},
		{"nested_comprehension",
			cs + `MATCH (a:A {k:'a'}), (b:A {k:'b'}) RETURN [z IN [y IN cs WHERE NOT (y)-[:R]->(b)] WHERE (z)-[:R]->(a) AND z.n <> 1 | z.n] AS r`,
			"[2]"},
		{"quantifier_inside_comprehension_predicate",
			cs + `MATCH (a:A {k:'a'}) RETURN [y IN cs WHERE any(w IN [a] WHERE (y)-[:R]->(w)) | y.n] AS r`,
			"[1, 2]"},
		{"pattern_comprehension_where",
			`MATCH (b:A {k:'b'}) RETURN size([(x:C)-[:R]->(:A) WHERE NOT (x)-[:R]->(b) | x.n]) AS r`,
			"2"},
		{"pattern_comprehension_unchanged",
			`MATCH (a:A {k:'a'}) RETURN size([(a)<-[:R]-(x) | x]) AS r`,
			"2"},
		{"set_rhs",
			`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A {k:'a'}) SET a.cnt = size([y IN cs WHERE (y)-[:R]->(a)]) RETURN a.cnt AS r`,
			"2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng := pp3309Graph(t)
			if got := pp3309Rows(t, eng, c.q); got != c.want {
				t.Errorf("%s\n  got  %s\n  want %s", c.q, got, c.want)
			}
		})
	}
}
