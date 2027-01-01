package cypher

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCountOfAnOptionalPath_4135: count(p) counts the paths that are there. For a path of fixed
// length from a bound node it counted the rows without one too, so that a statement that deletes
// what has a path deleted everything.
func TestCountOfAnOptionalPath_4135(t *testing.T) {
	testfw.Begin(t)
	const graph = "CREATE (x:A {v: 1})-[:R]->(y:B {v: 5}), (x)-[:R]->(:C), (y)-[:S]->(:C), (:A {v: 2}), (z:A {v: 3}), (z)-[:R]->(z)"
	parallel := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{ParallelScanThreshold: 1})
	serial := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	engines := map[string]*Engine{"default": NewEngine(lpgtest.StringFloat64(t)), "parallel": parallel, "serial": serial}
	for name, e := range engines {
		runWrite(t, e, graph)
		for _, pattern := range []string{
			"p = (a)-->(b)", "p = (a)<--(b)", "p = (b)-->(a)", "p = (a)--(b)", "p = (a)-[:R]->(b)-[:S]->(c)", "p = (a)-->(a)",
			"p = (a)-->(b:B)", "p = (c:C)<--(b)<--(a)", "p = (a)", "p = (b:Nobody)", "p = (b:Nobody)-->(a)",
			"p = (a)-[*1..2]->(b)", "p = (a)-->()-[*0..1]->(b)", "p = shortestPath((a)-[*]->(:C))", "p = (a)-->(b) WHERE b.v > 1",
		} {
			for _, tail := range []string{
				"RETURN %s AS n",
				"RETURN a.v AS v, %s AS n",
				"RETURN a.v AS v, count(*) AS r, %s AS n, count(b) AS nb",
				"RETURN a, %s AS n",
				"WITH a, %s AS n WHERE n > 0 RETURN a.v AS v, n",
				"WITH 1 AS x, null AS y, null AS z, a, p RETURN x, a.v AS v, %s AS n",
				"WITH *, 7 AS k UNWIND [1, 2] AS u RETURN u, %s AS n",
				"CALL { WITH p RETURN %s AS n } RETURN a.v AS v, n",
			} {
				if !strings.Contains(pattern, "(b") && strings.Contains(tail, "count(b)") {
					continue
				}
				ask := func(count string) []string {
					rows := drainRows(t, e, "MATCH (a:A) OPTIONAL MATCH "+pattern+" "+strings.Replace(tail, "%s", count, 1))
					slices.Sort(rows)
					return rows
				}
				got, want := ask("count(p)"), ask("size(collect(p))")
				if !slices.Equal(got, want) {
					t.Errorf("%s: %s, %s: %v, want %v", name, pattern, tail, got, want)
				}
			}
		}
		// A path that is there in every row, over the scans the parallel and the columnar aggregates read.
		for _, query := range []string{
			"MATCH p = (a:A) RETURN %s AS n", "MATCH p = (a) RETURN a.v AS v, %s AS n", "MATCH p = (a:A)-->(b) RETURN %s AS n",
			"MATCH p = (a:A)-->(b) WHERE b.v > 1 RETURN a.v AS v, %s AS n", "MATCH p = (a)-->(b)-->(c) RETURN %s AS n",
		} {
			got := drainRows(t, e, strings.Replace(query, "%s", "count(p)", 1))
			want := drainRows(t, e, strings.Replace(query, "%s", "size(collect(p))", 1))
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s: %v, want %v", name, query, got, want)
			}
		}
		// Every other place that asks whether the path is null: it is when its last node is.
		for _, pattern := range []string{"p = (a)-->(b)", "p = (a)<--(b)", "p = (b)<--(a)", "p = (a)-[:R]->(:B)-[:S]->(b)", "p = (a)-[*1..2]->(b)"} {
			for _, tail := range []string{
				"RETURN a.v AS v, @ IS NULL AS x", "RETURN a.v AS v, coalesce(@, 0) = 0 AS x", "RETURN a.v AS v, CASE WHEN @ IS NULL THEN 1 ELSE 2 END AS x",
				"WITH a, @ AS q WHERE q IS NOT NULL RETURN a.v AS v", "RETURN @ IS NULL AS x, count(*) AS n", "RETURN DISTINCT @ IS NULL AS x",
				"RETURN sum(CASE WHEN @ IS NULL THEN 1 ELSE 0 END) AS x", "RETURN count(CASE WHEN a.v > 0 THEN @ END) AS x", "RETURN a.v AS v, max(@) IS NULL AS x",
				"WITH a, @ AS q ORDER BY q WITH collect(q IS NULL) AS l RETURN l[size(l) - 1] AS x", "WITH a, b ORDER BY @ DESC WITH collect(b IS NULL) AS l RETURN l[0] AS x",
				"WITH DISTINCT @ AS q WHERE q IS NULL RETURN count(*) AS x", "RETURN a.v AS v, EXISTS { MATCH (z:C) WHERE @ IS NULL } AS x",
				"RETURN a.v AS v, [q IN [@] WHERE q IS NULL | 1] AS x", "CALL { WITH @ RETURN @ IS NULL AS x } RETURN a.v AS v, x",
			} {
				ask := func(v string) []string {
					rows := drainRows(t, e, "MATCH (a:A) OPTIONAL MATCH "+pattern+" "+strings.ReplaceAll(tail, "@", v))
					slices.Sort(rows)
					return rows
				}
				if got, want := ask("p"), ask("b"); !slices.Equal(got, want) {
					t.Errorf("%s: %s, %s: %v, want %v", name, pattern, tail, got, want)
				}
			}
		}
	}
	e := engines["default"]
	// The name of the path given to something else.
	for query, want := range map[string]string{
		"MATCH (a:A) OPTIONAL MATCH p = (a)-->(b) WITH a.v AS p, null AS y, null AS z RETURN count(p) AS n, sum(p) AS s":         "n=4|s=7",
		"MATCH (a:A) OPTIONAL MATCH p = (a)-->(b) WITH a AS p, null AS y, null AS z, 1 AS u RETURN count(p) AS n, sum(p.v) AS s": "n=4|s=7",
		"MATCH (a:A) OPTIONAL MATCH p = (a)-->(b) WITH 1 AS u, null AS y, null AS z, a.v AS p RETURN count(p) AS n, sum(p) AS s": "n=4|s=7",
	} {
		if rows := drainRows(t, e, query); len(rows) != 1 || rows[0] != want {
			t.Errorf("%s: %v, want %s", query, rows, want)
		}
	}
	for _, del := range []string{"DELETE p", "DETACH DELETE p"} { // a null path deletes nothing
		runWrite(t, e, "MATCH (a:A {v: 2}) OPTIONAL MATCH p = (a)-->(b) "+del)
		if rows := drainRows(t, e, "MATCH (a:A) RETURN count(a) AS n"); len(rows) != 1 || rows[0] != "n=3" {
			t.Errorf("%s of a null path left %v, want n=3", del, rows)
		}
	}
	runWrite(t, e, "MATCH (a:A) OPTIONAL MATCH p = (a)-->(b) WITH a, count(p) AS c WHERE c > 0 DETACH DELETE a")
	if rows := drainRows(t, e, "MATCH (a:A) RETURN a.v AS v"); len(rows) != 1 || rows[0] != "v=2" {
		t.Errorf("the delete left %v, want the one node without a relationship", rows)
	}
}
