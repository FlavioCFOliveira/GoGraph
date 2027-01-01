package cypher_test

// row_materialisation_3335_test.go — values nobody reads are not built (rmp
// #3335): a path the expression does not name, a path measured only with
// length(), the nodes of a collected list read only through size() or UNWIND,
// the nodes of a pattern comprehension read only through size(), and the node a
// CASE item of a WITH chooses. Every shape returns exactly what the whole
// materialisation returned; only allocation tells them apart.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// rowStrings renders every row of q as one string per row, columns in name
// order, in the order the rows arrive.
func rowStrings(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	rows := nodeRefRows(t, eng, q)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		cols := make([]string, 0, len(r))
		for k := range r {
			cols = append(cols, k)
		}
		slices.Sort(cols)
		var b strings.Builder
		for _, c := range cols {
			fmt.Fprintf(&b, "%s=%v|", c, r[c])
		}
		out = append(out, b.String())
	}
	return out
}

// assertSameRows fails unless q and control return the same rows in the same
// order, and at least one.
func assertSameRows(t *testing.T, eng *cypher.Engine, q, control string) {
	t.Helper()
	got, want := rowStrings(t, eng, q), rowStrings(t, eng, control)
	if len(want) == 0 {
		t.Fatalf("%q: the control returned no row", control)
	}
	if !slices.Equal(got, want) {
		n := min(len(got), len(want), 3)
		t.Fatalf("%q:\n got %d rows %v\nwant %d rows %v (control %q)", q, len(got), got[:n], len(want), want[:n], control)
	}
}

// TestRowMaterialisation_SameResults pins every shape against a control that
// reads the same values through a reader the optimisations do not apply to, so
// the control materialises them whole as before.
func TestRowMaterialisation_SameResults(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(nodeRefGraph(t))
	for _, tc := range []struct{ q, control string }{
		// length(p) as the only use, against relationships(p), which builds it.
		{`MATCH p = (u:P)-[:K*1..2]->(v:P) RETURN length(p) AS l, count(*) AS c ORDER BY l`,
			`MATCH p = (u:P)-[:K*1..2]->(v:P) RETURN size(relationships(p)) AS l, count(*) AS c ORDER BY l`},
		{`MATCH p = (u:P)-[:K]->(:P)-[:K]->(w:P) RETURN length(p) AS l, count(*) AS c`,
			`MATCH p = (u:P)-[:K]->(:P)-[:K]->(w:P) RETURN size(relationships(p)) AS l, count(*) AS c`},
		{`MATCH (a:P {rank: 0}) MATCH p = shortestPath((a)-[:K*..6]-(x:P)) WHERE x <> a RETURN length(p) / 2 AS h, count(x) AS c ORDER BY h`,
			`MATCH (a:P {rank: 0}) MATCH p = shortestPath((a)-[:K*..6]-(x:P)) WHERE x <> a RETURN size(relationships(p)) / 2 AS h, count(x) AS c ORDER BY h`},
		{`MATCH p = (u:P)-[:K*1..2]->(v:P) WHERE length(p) = 2 AND v <> u RETURN count(*) AS c`,
			`MATCH p = (u:P)-[:K*1..2]->(v:P) WHERE size(relationships(p)) = 2 AND v <> u RETURN count(*) AS c`},
		{`MATCH (u:P) OPTIONAL MATCH p = (u)-[:NONE]->(x) RETURN length(p) AS l, count(*) AS c`,
			`MATCH (u:P) OPTIONAL MATCH p = (u)-[:NONE]->(x) RETURN size(relationships(p)) AS l, count(*) AS c`},
		// length(p) with another use of p is a whole path.
		{`MATCH p = (u:P)-[:K]->(v:P) WHERE u.rank < 3 RETURN u.rank AS r, length(p) AS l, [n IN nodes(p) | n.rank] AS ns ORDER BY r, ns`,
			`MATCH p = (u:P)-[:K]->(v:P) WHERE u.rank < 3 RETURN u.rank AS r, size(relationships(p)) AS l, [n IN nodes(p) | n.rank] AS ns ORDER BY r, ns`},
		// collect() read through size() and UNWIND, against a list the analysis
		// refuses (vs[0] reads it otherwise).
		{`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs WHERE size(vs) >= 2 UNWIND vs AS a UNWIND vs AS b WITH u, a, b WHERE a.rank < b.rank RETURN u.rank AS u, a.rank AS a, b.rank AS b, labels(a) AS l, b.name AS n ORDER BY u, a, b`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs WITH u, vs, vs[0] AS x WHERE size(vs) >= 2 UNWIND vs AS a UNWIND vs AS b WITH u, a, b WHERE a.rank < b.rank RETURN u.rank AS u, a.rank AS a, b.rank AS b, labels(a) AS l, b.name AS n ORDER BY u, a, b`},
		{`MATCH (u:P)-[:K]->(v:P) WITH u, count(v) AS n, collect(v) AS vs UNWIND vs AS v OPTIONAL MATCH (v)-[:K]->(s:P) RETURN u.rank AS u, n, count(DISTINCT s) AS s ORDER BY u`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, count(v) AS n, collect(v) AS vs WITH u, n, vs, vs[0] AS x UNWIND vs AS v OPTIONAL MATCH (v)-[:K]->(s:P) RETURN u.rank AS u, n, count(DISTINCT s) AS s ORDER BY u`},
		{`MATCH (u:P)-[:K]->(v:P) WITH u.age AS g, collect(DISTINCT v) AS vs UNWIND vs AS a RETURN g, a ORDER BY g, a.rank`,
			`MATCH (u:P)-[:K]->(v:P) WITH u.age AS g, collect(DISTINCT v) AS vs WITH g, vs, vs[0] AS x UNWIND vs AS a RETURN g, a ORDER BY g, a.rank`},
		{`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs UNWIND vs AS a UNWIND vs AS b WITH a, b WHERE a = b RETURN count(*) AS c, count(DISTINCT a) AS d`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs WITH vs, vs[0] AS x UNWIND vs AS a UNWIND vs AS b WITH a, b WHERE a = b RETURN count(*) AS c, count(DISTINCT a) AS d`},
		{`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs WITH u, size(vs) AS n RETURN sum(n) AS s`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs WITH u, size(vs) AS n, vs[0] AS x RETURN sum(n) AS s`},
		// A collected scalar column stays scalar through UNWIND, even where its
		// integers are node ids.
		{`UNWIND range(0, 600) AS x WITH x % 3 AS k, collect(x) AS xs UNWIND xs AS y RETURN k, y ORDER BY k, y`,
			`UNWIND range(0, 600) AS x WITH x % 3 AS k, collect(x) AS xs WITH k, xs, xs[0] AS z UNWIND xs AS y RETURN k, y ORDER BY k, y`},
		// A pattern comprehension read only through size().
		{`MATCH (u:P)-[:K]->(v:P) WITH u, v, size([(v)<-[:K]-(c:P) | c]) AS n RETURN u.rank AS u, sum(n) AS n ORDER BY u`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, v, [(v)<-[:K]-(c:P) | c] AS cs RETURN u.rank AS u, sum(size(cs)) AS n ORDER BY u`},
		// A CASE item choosing a node, null-tested, distinct, then read.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, CASE WHEN v.rank % 2 = 0 THEN v WHEN v.rank % 3 = 0 THEN u END AS d WHERE d IS NOT NULL WITH DISTINCT u, d RETURN u.rank AS u, d.rank AS d, labels(d) AS l, d.name AS n ORDER BY u, d`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, CASE WHEN v.rank % 2 = 0 THEN head([v]) WHEN v.rank % 3 = 0 THEN head([u]) END AS d WHERE d IS NOT NULL WITH DISTINCT u, d RETURN u.rank AS u, d.rank AS d, labels(d) AS l, d.name AS n ORDER BY u, d`},
		{`MATCH (u:P)-[:K]->(v:P) WITH u, CASE WHEN v.rank % 2 = 0 THEN v END AS d WHERE d IS NOT NULL RETURN u.rank AS u, count(DISTINCT d) AS n ORDER BY u`,
			`MATCH (u:P)-[:K]->(v:P) WITH u, CASE WHEN v.rank % 2 = 0 THEN head([v]) END AS d WHERE d IS NOT NULL RETURN u.rank AS u, count(DISTINCT d) AS n ORDER BY u`},
		{`MATCH (u:P)-[:K]->(v:P) WITH CASE WHEN v.rank < 10 THEN v END AS d WHERE d IS NOT NULL WITH d RETURN d ORDER BY d.rank`,
			`MATCH (u:P)-[:K]->(v:P) WITH CASE WHEN v.rank < 10 THEN head([v]) END AS d WHERE d IS NOT NULL WITH d RETURN d ORDER BY d.rank`},
		// A CASE tested for null returns relationships, nodes, properties, null
		// rows of an OPTIONAL MATCH, and a nested CASE (rmp #3571).
		{`MATCH (u:P)-[r:K]->(v:P) WHERE CASE WHEN r.w > 2 THEN r WHEN v.rank < 5 THEN v ELSE v.missing END IS NOT NULL RETURN u.rank AS u, v.rank AS v ORDER BY u, v`,
			`MATCH (u:P)-[r:K]->(v:P) WHERE CASE WHEN r.w > 2 THEN head([r]) WHEN v.rank < 5 THEN head([v]) ELSE v.missing END IS NOT NULL RETURN u.rank AS u, v.rank AS v ORDER BY u, v`},
		{`MATCH (u:P) OPTIONAL MATCH (u)-[:NONE]->(x) WITH u, x WHERE CASE WHEN u.rank < 9 THEN x ELSE CASE WHEN u.rank < 20 THEN u END END IS NULL RETURN u.rank AS u, x ORDER BY u`,
			`MATCH (u:P) OPTIONAL MATCH (u)-[:NONE]->(x) WITH u, x WHERE CASE WHEN u.rank < 9 THEN head([x]) ELSE CASE WHEN u.rank < 20 THEN head([u]) END END IS NULL RETURN u.rank AS u, x ORDER BY u`},
		{`MATCH (u:P)-[:K]->(v:P) RETURN u.rank AS u, v.rank AS v, CASE v.rank % 2 WHEN 0 THEN v END IS NULL AS b ORDER BY u, v`,
			`MATCH (u:P)-[:K]->(v:P) RETURN u.rank AS u, v.rank AS v, CASE v.rank % 2 WHEN 0 THEN head([v]) END IS NULL AS b ORDER BY u, v`},
		// Several property reads of one node, batched.
		{`MATCH (n:P) WHERE n.age >= 10 AND n.age < 20 AND n.name STARTS WITH 'name-1' RETURN n.rank AS r, n.email AS e, n.name AS nm, n.missing AS m ORDER BY r`,
			`MATCH (n:P) WHERE properties(n).age >= 10 AND properties(n).age < 20 AND properties(n).name STARTS WITH 'name-1' RETURN properties(n).rank AS r, properties(n).email AS e, properties(n).name AS nm, properties(n).missing AS m ORDER BY r`},
	} {
		assertSameRows(t, eng, tc.q, tc.control)
	}
}

// TestRowMaterialisation_ReturnsWholeNodes pins what a client receives from a
// carried list element and a carried CASE result: whole nodes.
func TestRowMaterialisation_ReturnsWholeNodes(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(nodeRefGraph(t))
	for _, tc := range []struct {
		q    string
		rows int
	}{
		{`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs UNWIND vs AS d RETURN d`, nodeRefNodes * nodeRefOutDegree},
		{`MATCH (u:P)-[:K]->(v:P) WITH CASE WHEN v.rank >= 0 THEN v END AS d WITH d WHERE d IS NOT NULL RETURN d`, nodeRefNodes * nodeRefOutDegree},
	} {
		rows := nodeRefRows(t, eng, tc.q)
		if len(rows) != tc.rows {
			t.Fatalf("%q: %d rows, want %d", tc.q, len(rows), tc.rows)
		}
		for _, r := range rows {
			assertWholeNode(t, r["d"])
		}
	}
	// A scalar collected and unwound stays an integer.
	for _, r := range nodeRefRows(t, eng, `UNWIND range(0, 20) AS x WITH collect(x) AS xs UNWIND xs AS y RETURN y`) {
		if _, ok := r["y"].(expr.IntegerValue); !ok {
			t.Fatalf("y = %T %v, want an integer", r["y"], r["y"])
		}
	}
}

// TestRowMaterialisation_AllocationBound pins the work rmp #3335 and #3336
// remove. Allocations per input row, measured on this fixture (darwin/arm64)
// before (a21e6b49) → after; the bound sits between them.
func TestRowMaterialisation_AllocationBound(t *testing.T) {
	eng := cypher.NewEngine(nodeRefGraph(t))
	ctx := context.Background()
	const edges = nodeRefNodes * nodeRefOutDegree
	for _, tc := range []struct {
		q        string
		rows     float64
		maxPerRw float64
		noRace   string // non-empty: the case is skipped under the race detector, with this reason
	}{
		// A filter that does not read the path: 61.44 → 8.28.
		{`MATCH p = (u:P)-[:K*2..2]->(v:P) WHERE v <> u RETURN count(*) AS c`, edges * nodeRefOutDegree, 30, ""},
		// length(p) as the only use of the path: 61.44 → 9.28.
		{`MATCH p = (u:P)-[:K*2..2]->(v:P) RETURN length(p) AS l, count(*) AS c`, edges * nodeRefOutDegree, 30, ""},
		// The Q087 shape: 16.07 → 2.04.
		{`MATCH (a:P) WHERE a.rank < 4 MATCH p = shortestPath((a)-[:K*..6]-(x:P)) WHERE x <> a RETURN length(p) / 2 AS h, count(x) AS c`, 4 * nodeRefNodes, 8, ""},
		// collect() read through size() and UNWIND (the Q060 shape): 13.46 → 6.89.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs WHERE size(vs) >= 2 UNWIND vs AS a RETURN sum(a.rank) AS s`, edges, 10, "sync.Pool drops random Puts under -race, so rowCtxPool rebuilds its values: 9.7-10.0 vs bound 10 (6.69 without -race)"},
		// collect() read through size() only: 12.45 → 4.16.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, collect(v) AS vs RETURN sum(size(vs)) AS s`, edges, 8, ""},
		// A pattern comprehension read through size() (the Q044 shape): 46.45 → 11.57.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, v, size([(v)<-[:K]-(c:P) | c]) AS n RETURN sum(n) AS s`, edges, 28, ""},
		// A CASE item choosing a node, then null-tested (the Q033 shape): 17.57 →
		// 14.31; 15.82 → 5.83 once the filter pushed below the WITH stopped loading
		// the node it tests for null (rmp #3571), hence the lower bound.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, CASE WHEN v.rank % 2 = 0 THEN v END AS d WHERE d IS NOT NULL RETURN u.rank AS u, count(DISTINCT d) AS n`, edges, 10, ""},
		// A carried node null-tested by a filter: 9.30 → 0.58.
		{`MATCH (u:P)-[:K]->(v:P) WITH u, v WHERE v IS NOT NULL RETURN count(*) AS c`, edges, 4, ""},
	} {
		t.Run(tc.q, func(t *testing.T) {
			if raceOn && tc.noRace != "" {
				t.Skip(tc.noRace)
			}
			run := func() {
				res, err := eng.Run(ctx, tc.q, nil)
				if err != nil {
					t.Fatalf("Run %q: %v", tc.q, err)
				}
				for res.Next() {
				}
				if err := res.Err(); err != nil {
					t.Fatalf("Err %q: %v", tc.q, err)
				}
				_ = res.Close()
			}
			run()
			skipAllocationGate(t)
			perRow := testing.AllocsPerRun(3, run) / tc.rows
			t.Logf("%q: %.2f allocs per input row", tc.q, perRow)
			if perRow > tc.maxPerRw {
				t.Errorf("%q: %.2f allocs per input row, want <= %.2f (the unread values are built again)", tc.q, perRow, tc.maxPerRw)
			}
		})
	}
}
