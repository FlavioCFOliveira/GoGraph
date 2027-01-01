package cypher_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// foreachClauses3909 are updating clauses over the node a and the number x.
var foreachClauses3909 = []string{
	"MERGE (m:Q)", "MERGE (m:Q {k: x})", "MERGE (m)", "MERGE (a)-[:T]->(m:Q)", "MERGE (m:Q) ON CREATE SET a.w = 1 ON MATCH SET a.w = a.w + x",
	"CREATE (:Q)", "CREATE (:Q {k: x})", "CREATE (:Q {k: COUNT { MATCH (z:Q) }})",
	"SET a.w = coalesce(a.w, 0) * 10 + x", "SET a.w = COUNT { MATCH (z:Q) }",
	"FOREACH (y IN [x, x + 1] | MERGE (m:Q {k: y}) CREATE (:Q))",
	"FOREACH (y IN COLLECT { MATCH (z:Q {k: x}) RETURN z } | DETACH DELETE y)",
}

// The body of a FOREACH runs for one element after the other, all its clauses for the
// first before the second (rmp #3909): the graph is the one that a statement for each
// element leaves.
func TestForeachRunsByElement_3909(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	run := func(statements ...string) string {
		t.Helper()
		mustRun3040(t, eng, "MATCH (n) DETACH DELETE n")
		mustRun3040(t, eng, "CREATE (:A {k: 1, w: 1})-[:R]->(:B {k: 2}), (:Q {k: 2})")
		for _, q := range statements {
			mustRun3040(t, eng, q)
		}
		_, rows, err := run3040(t, eng, "MATCH (n) OPTIONAL MATCH (n)-[r]->(m) RETURN [labels(n), properties(n), type(r), properties(m)] AS x")
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = strings.ReplaceAll(wholeValue(row["x"]), "expr.", "")
		}
		slices.Sort(out)
		return strings.Join(out, "\n")
	}
	for _, first := range foreachClauses3909 {
		for _, second := range foreachClauses3909 {
			body := first + " " + strings.ReplaceAll(second, "(m", "(p") // m may be bound
			var single []string
			for x := 1; x <= 3; x++ {
				single = append(single, "MATCH (a:A) WITH a, "+strconv.Itoa(x)+" AS x "+body)
			}
			want := run(single...)
			if got := run("MATCH (a:A) FOREACH (x IN [1, 2, 3] | " + body + ")"); got != want {
				t.Errorf("%s\n got %s\nwant %s", body, got, want)
			}
		}
	}
}

func TestForeachMergeSeesWrites_3909(t *testing.T) {
	testfw.Begin(t).Parallel()
	const count = " WITH count(*) AS o MATCH (n) RETURN count(n)"
	checkScopeCases(t, []scopeCase{
		{query: "WITH 1 AS o FOREACH (b IN [1, 2] | MERGE () CREATE ())" + count, want: "8"},
		{query: "WITH 1 AS o FOREACH (b IN [1, 2] | MERGE (x:B) CREATE (y:B))" + count, want: "5"},
		{query: "WITH 1 AS o FOREACH (b IN [1, 2] | FOREACH (c IN [1, 2] | MERGE (x:Q) CREATE (y:Q)))" + count, want: "18"},
		// Each row runs the whole FOREACH before the next.
		{query: "UNWIND [1, 2] AS z FOREACH (b IN [1, 2] | MERGE (x:Q) CREATE (y:Q))" + count, want: "18"},
		{query: "WITH 1 AS o FOREACH (b IN [] | MERGE () CREATE ())" + count, want: "2"},
		{query: "WITH 1 AS o FOREACH (b IN null | MERGE () CREATE ())" + count, want: "2"},
	})
}

// The variable of a FOREACH may have the name of a node that the statement deletes on an
// earlier row (rmp #3910).
func TestForeachDeletesShadowed_3910(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct{ statement, used, fresh string }{
		{"MATCH ()-[]-(r) FOREACH (# IN [r] | DETACH DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (# IN [r, r] | DETACH DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (# IN [[r]] | DETACH DELETE #[0]) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (# IN [{k: r}] | DETACH DELETE #.k) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (# IN [coalesce(r)] | DETACH DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (# IN [CASE WHEN true THEN r END] | DETACH DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (# IN [r] | FOREACH (# IN [#] | DETACH DELETE #)) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[r]-() FOREACH (# IN [r] | DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH r = ()-[]-() FOREACH (# IN [r] | DETACH DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[r*1..2]-() FOREACH (# IN r | DELETE #) RETURN 1 AS n", "r", "x"},
		{"MATCH ()-[]-(r) FOREACH (y IN [r] | DETACH DELETE y) WITH r AS # RETURN id(#) AS n", "y", "x"},
		// The other ways to give the name to something else.
		{"MATCH ()-[]-(r) DETACH DELETE r RETURN id(r) AS n, 1 AS #", "r", "x"},
		{"MATCH ()-[]-(r) DETACH DELETE r WITH r AS q, 77 AS # RETURN id(q) AS n, # AS m", "r", "x"},
		{"MATCH ()-[]-(r) DETACH DELETE r WITH id(r) AS # RETURN # AS n", "r", "x"},
		{"MATCH ()-[]-(r) DETACH DELETE r WITH count(*) + 76 AS # RETURN # AS n", "r", "x"},
		{"MATCH ()-[]-(r) UNWIND [66] AS n DETACH DELETE r WITH n AS # RETURN # AS n ORDER BY #", "r", "x"},
		{"MATCH ()-[]-(r) DETACH DELETE r WITH collect(id(r)) AS l UNWIND l AS # RETURN # AS n", "r", "x"},
		{"MATCH ()-[]-(r) DETACH DELETE r WITH collect(r) AS l UNWIND l AS # RETURN id(#) AS n", "r", "x"},
	} {
		t.Run(c.statement, func(t *testing.T) {
			run := func(name string) string {
				eng := newEngine3040(t)
				mustRun3040(t, eng, droppedGraph)
				q := strings.ReplaceAll(c.statement, "#", name)
				cols, rows, err := run3040(t, eng, q)
				if err != nil {
					t.Errorf("%s: %v", q, err)
				}
				var out strings.Builder
				for _, row := range rows {
					for _, col := range cols {
						if col != name {
							out.WriteString(col + " = ")
						}
						out.WriteString(wholeValue(row[col]) + "|")
					}
					out.WriteString("\n")
				}
				out.WriteString(singleValue3040(t, eng, "MATCH (n) OPTIONAL MATCH (n)-[r]->() RETURN [count(n), count(r)] AS x", "x").String())
				return out.String()
			}
			if got, want := run(c.used), run(c.fresh); got != want {
				t.Errorf("# = %s: %s\n# = %s: %s", c.used, got, c.fresh, want)
			}
		})
	}
	checkScopeCases(t, []scopeCase{
		{query: "MATCH ()-[]-(r) FOREACH (r IN [r] | DETACH DELETE r) RETURN count(*)", want: "4"},
	})
}
