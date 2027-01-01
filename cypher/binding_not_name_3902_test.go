package cypher_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// rebindings3902 are statements that bind the variable # after a write, or that write
// through it. The first name was another variable before, the second is new: the
// statement means the same with both.
var rebindings3902 = []struct{ statement, used, fresh string }{
	// A name that a WITH dropped, or that CALL does not import, is read anew.
	{"UNWIND [1, 2] AS x CREATE (c) WITH c CALL { MATCH (#) RETURN 1 AS y } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c CALL { MATCH (z) RETURN 1 AS y UNION ALL MATCH (#) RETURN 2 AS y } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c CALL { WITH c RETURN 1 AS y UNION MATCH (#) RETURN 2 + # {.k}.k AS y } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c CALL { WITH c WITH 1 AS o MATCH (#) RETURN 1 AS y } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c CALL { CALL { MATCH (#) RETURN 1 AS y } RETURN y } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c CALL { WITH c CALL { MATCH (#) RETURN 1 AS y } RETURN y } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c, x CALL { WITH x RETURN COUNT { MATCH (#) } AS y } RETURN sum(y) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH c, x CALL { WITH x RETURN size([(#)-[:R]->() | 1]) AS y } RETURN sum(y) AS n", "c", "z"},
	{"MATCH (m) MATCH (c) WITH c CALL { CREATE (#) } RETURN count(*) AS n", "c", "z"},
	{"MATCH (m) MATCH (c) WITH c CALL { WITH c WITH 1 AS o CREATE (#) } RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x MATCH (#) RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x OPTIONAL MATCH (#) RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c:N) WITH x MERGE (#:N) RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x RETURN COUNT { MATCH (#) } AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c)-[:R]->() WITH x RETURN COUNT { (#)-[:R]->() } AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c)-[:R]->() WITH x RETURN size([(#)-[:R]->() | 1]) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x RETURN size(COLLECT { MATCH (#) RETURN 1 }) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c:N {i: x}) WITH x RETURN EXISTS { MATCH (#:N {i: 2}) } AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x UNWIND [COUNT { MATCH (#) }] AS n RETURN n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x WITH x WHERE COUNT { MATCH (#) } = 5 RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x CREATE (:L {k: COUNT { MATCH (#) }}) RETURN x", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH x FOREACH (y IN [COUNT { MATCH (#) }] | CREATE (:L {k: y})) RETURN x", "c", "z"},
	// Above DISTINCT only the columns are left.
	{"UNWIND [1, 2] AS x CREATE (c) WITH DISTINCT x WHERE COUNT { MATCH (#) } = 5 RETURN count(*) AS n", "c", "z"},
	{"UNWIND [1, 2] AS x CREATE (c) WITH DISTINCT x ORDER BY COUNT { MATCH (#) }, -x RETURN x", "c", "z"},
	// An alias that repeats the name of a node, a relationship or a scalar.
	{"MATCH ()-[s]-(), (b)-[]-(c) WITH b AS #, c SET c.w = 1 SET #.w = 2 RETURN 1 AS n", "s", "t"},
	{"MATCH ()-[s]-(), (b)-[]-(c) WITH b AS #, c SET #.w = 2 SET c.w = 1 RETURN 1 AS n", "s", "t"},
	{"MATCH (b)-[s]-(c) WITH s AS #, c SET c.w = 1 SET #.w = 2 RETURN 1 AS n", "b", "t"},
	{"UNWIND [1] AS s MATCH (b)-[]-(c) WITH b AS #, c SET c.w = 1 CREATE (:L {k: #.w}) RETURN 1 AS n", "s", "t"},
	{"MATCH (b)-[s]->(c) WITH s AS #, c DELETE # SET c.w = 1 RETURN 1 AS n", "b", "t"},
	{"MATCH (n)-->(m) WITH m AS #, n AS p SET p.w = 1 SET #.w = 2 RETURN 1 AS n", "n", "q"},
	{"MATCH (a)-->(b) CREATE (c:Q) WITH b AS #, a SET a.w = a.k RETURN #.w AS w", "c", "q"},
	{"MATCH (a)-->(b) CREATE (c:Q) WITH b AS #, a SET a.w = 1 SET #.w = 2 RETURN 1 AS n", "c", "q"},
	{"MATCH (a)-->(b) CREATE (c:Q) SET c.w = 1, a.w = a.k WITH b AS # RETURN #.w AS w", "c", "q"},
	{"MATCH (n) SET n.w = n.k WITH COLLECT { MATCH (m) WHERE m.k = 3 - n.k RETURN m }[0] AS # RETURN #.w AS w", "n", "q"},
	{"MATCH (n) SET n.w = n.k WITH COLLECT { MATCH (m) WHERE m.k = 3 - n.k RETURN m }[0] AS # ORDER BY #.w DESC RETURN #.k AS k", "n", "q"},
	{"MATCH (n) SET n.w = n.k WITH COLLECT { MATCH (m) WHERE m.k = 3 - n.k RETURN m }[0] AS # WHERE #.w > 0 RETURN #.k AS k", "n", "q"},
	{"MATCH (n) WHERE n.k > 0 AND n.k < 3 WITH COLLECT { MATCH (m) WHERE m.j = 2 RETURN m }[0] AS # SET #.k = 9 RETURN 1 AS n", "n", "q"},
	{"MATCH (n) WHERE n.k > 0 AND n.k < 3 WITH n.k AS k MATCH (#:B) SET #.k = 9 RETURN 1 AS n", "n", "q"},
	// A name that an expression binds itself.
	{"MATCH (n) SET n.w = n.k SET n.z = reduce(s = 0, # IN COLLECT { MATCH (m) RETURN m } | s + #.w) RETURN 1 AS n", "n", "q"},
	{"MATCH (n) SET n.w = n.k RETURN [# IN COLLECT { MATCH (m) RETURN m } | #.w] AS l", "n", "q"},
	{"MATCH (n) SET n.w = n.k RETURN all(# IN COLLECT { MATCH (m) RETURN m } WHERE #.w > 0) AS l", "n", "q"},
	{"MATCH (n) SET n.w = n.k FOREACH (# IN COLLECT { MATCH (m) RETURN m } | SET #.z = #.w) RETURN 1 AS n", "n", "q"},
}

// The clauses of a statement are separated by what its variables hold, not by their names
// (rmp #3902, #3903).
func TestConflictsByBinding_3902(t *testing.T) {
	testfw.Begin(t).Parallel()
	// run returns the rows of q and the graph it leaves. Each statement has a graph of
	// its own, so that both scan it in one order.
	run := func(t *testing.T, q string) string {
		t.Helper()
		eng := newEngine3040(t)
		mustRun3040(t, eng, "CREATE (a:A {k: 1, j: 1})-[:R]->(b:B {k: 2, j: 2}), (b)-[:S]->(a), (b)-[:R]->(:C {k: 1, j: 3})")
		cols, rows, err := run3040(t, eng, q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
		}
		out := fmt.Sprintln(len(rows), "rows")
		for _, row := range rows {
			for _, col := range cols {
				out += wholeValue(row[col]) + "|"
			}
			out += "\n"
		}
		_, rows, err = run3040(t, eng, "MATCH (n) OPTIONAL MATCH (n)-[r]->(m) RETURN [labels(n), properties(n), type(r), properties(r), properties(m)] AS x")
		if err != nil {
			t.Fatal(err)
		}
		graph := make([]string, 0, len(rows))
		for _, row := range rows {
			graph = append(graph, wholeValue(row["x"]))
		}
		slices.Sort(graph)
		return strings.ReplaceAll(out+strings.Join(graph, "\n"), "expr.", "")
	}
	for _, c := range rebindings3902 {
		t.Run(c.statement, func(t *testing.T) {
			got := run(t, strings.ReplaceAll(c.statement, "#", c.used))
			if want := run(t, strings.ReplaceAll(c.statement, "#", c.fresh)); got != want {
				t.Errorf("# = %s: %s\n# = %s: %s", c.used, got, c.fresh, want)
			}
		})
	}
}

func TestConflictsByBindingValues_3902(t *testing.T) {
	testfw.Begin(t).Parallel()
	const read = " WITH count(*) AS o MATCH (n) WITH n ORDER BY n.k RETURN collect(n.w)"
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (n) DETACH DELETE n WITH count(*) AS o CREATE (), () WITH count(*) AS o UNWIND [1, 2] AS x CREATE (c) WITH c CALL { MATCH (c) RETURN 1 AS y } RETURN count(*) AS n", want: "8"},
		{query: "MATCH ()-[s]-(), (b)-[]-(c) WITH b AS s, c SET c.w = 1 SET s.w = 2" + read, want: "[2, 2]"},
		{query: "MATCH (n) SET n.w = n.k SET n.z = reduce(s = 0, n IN COLLECT { MATCH (m) RETURN m } | s + n.w) RETURN collect(DISTINCT n.z)", want: "[3]"},
	})
}
