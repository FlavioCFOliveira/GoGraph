package cypher

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPatternsOverDeletedNode_4139: no form of a pattern finds a node that the statement has
// deleted, as a clause and in an expression; each finds the node when it is not deleted.
func TestPatternsOverDeletedNode_4139(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	// One engine for all: each has a page cache of its own.
	e := NewEngine(lpgtest.StringFloat64(t))
	answer := func(q string) string {
		t.Helper()
		for _, s := range []string{
			"MATCH (n) DETACH DELETE n",
			"CREATE (:N {i: 0}), (:N {i: 1}), (a:N {i: 2}), (b:N {i: 3}), (a)-[:R]->(b), (b)-[:S]->(a)",
		} {
			rows4072(t, s)(e.RunInTx(t.Context(), s, nil))
		}
		return answer4073(t, e, q)
	}
	const bind = "MATCH (x:N {i: 2}) "
	deletions := map[string]string{
		"DETACH DELETE":   "DETACH DELETE x WITH x ",
		"no WITH":         "WITH x DETACH DELETE x WITH * ",
		"FOREACH":         "FOREACH (z IN [x] | DETACH DELETE z) WITH x ",
		"CALL":            "CALL { WITH x DETACH DELETE x } WITH x ",
		"IN TRANSACTIONS": "CALL { WITH x DETACH DELETE x } IN TRANSACTIONS WITH x ",
		"out of a list":   "WITH collect(x) AS l FOREACH (z IN l | DETACH DELETE z) WITH l[0] AS x ",
	}
	ways := slices.Sorted(maps.Keys(deletions))
	for _, pattern := range []string{
		"(x)", "p = (x)", "(x {i: 2})", "(x), (y:N)", "(y:N), (x)",
		"(x)-[*0..1]->(y)", "(x)-[*0]-(y)", "p = (x)<-[*0..2]-(y)", "(x)-[*0..1]-(x)", "(y)-[*0..1]->(x)", "(x)-[rs*0..1]->(y)-[*0..1]-(z)",
		"p = shortestPath((x)-[*0..]-(x))", "p = allShortestPaths((x)-[*0..]-(x))",
		"(y:N), p = shortestPath((x)-[*0..]-(y))", "(y:N), p = allShortestPaths((y)-[*0..3]-(x))",
	} {
		reads := []string{"MATCH " + pattern + " RETURN count(*) > 0", "OPTIONAL MATCH " + pattern + " WITH x, 1 AS one MATCH " + pattern + " RETURN count(*) > 0"}
		if strings.Contains(pattern, "(y)") && !strings.Contains(pattern, "shortest") {
			reads = append(reads, "OPTIONAL MATCH "+pattern+" RETURN y IS NOT NULL")
		}
		if !strings.Contains(pattern, "= ") {
			for _, e := range []string{"EXISTS { MATCH # }", "COUNT { MATCH # } > 0", "size(COLLECT { MATCH # RETURN 1 }) > 0", "[q IN [x] | EXISTS { MATCH # }][0]"} {
				if strings.Contains(e, "q IN") {
					e = strings.Replace(e, "#", strings.ReplaceAll(pattern, "x", "q"), 1)
				}
				reads = append(reads, "RETURN "+strings.Replace(e, "#", pattern, 1))
			}
			if strings.Contains(pattern, "*") {
				predicate := strings.NewReplacer("(y)", "()", "(z)", "()", "rs", "").Replace(pattern)
				reads = append(reads, "RETURN size(["+pattern+" | 1]) > 0", "RETURN size([k IN [1] WHERE "+predicate+"]) > 0",
					"WITH x WHERE "+predicate+" RETURN count(*) > 0")
			}
		}
		for _, read := range reads {
			if got := answer(bind + "WITH x " + read); got != "true" {
				t.Errorf("not deleted, %s: %s, want true", read, got)
			}
			// One way is enough for a read; the others take turns.
			for _, name := range []string{"DETACH DELETE", testfw.Pick(r, ways)} {
				del := deletions[name]
				if got := answer(bind + del + read); got != "false" {
					t.Errorf("%s, %s: %s, want false", name, read, got)
				}
			}
		}
	}
	// A deleted relationship, bound from both ends of the pattern or from none.
	for _, pattern := range []string{"()-[r]->()", "()-[r]-()", "()<-[r]-()", "(a)-[r]->(b)"} {
		const bind = "MATCH (a:N {i: 3})-[r]->(b) "
		read := "WITH a, r, b MATCH " + pattern + " RETURN count(*) > 0"
		if got := answer(bind + read); got != "true" {
			t.Errorf("not deleted, %s: %s", pattern, got)
		}
		if got := answer(bind + "DELETE r " + read); got != "false" {
			t.Errorf("deleted, %s: %s, want false", pattern, got)
		}
	}
}
