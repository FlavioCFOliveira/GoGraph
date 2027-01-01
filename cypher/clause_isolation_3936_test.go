package cypher_test

// clause_isolation_3936_test.go — a clause does not change what an earlier one still has to
// read: a body that writes through a variable with the name of an outer one (rmp #3936), and
// a copy of a whole entity before a write to its source (rmp #3937).
//
// Layer: short.

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestClauseIsolation_3936 runs each statement as it is, and with a collect() that completes
// the first clauses, where "|" stands, before the next one starts. Both leave one graph.
func TestClauseIsolation_3936(t *testing.T) {
	testfw.Begin(t).Parallel()
	const setup = "CREATE (a:A {i: 1, j: 1}), (b:A {i: 1, j: 2}), (c:B {i: 1, j: 3}), (a)-[:S {n: 1}]->(a), (b)-[:S {n: 2}]->(a), (c)-[:S {n: 3}]->(b), (b)-[:S {n: 4}]->(b)"
	outcome := func(stmt string) string {
		part := cypher.NewScope(t)
		defer part.End()
		eng := cypher.NewEngine(lpgtest.StringFloat64(part))
		var out []string
		for _, s := range []string{setup, stmt, "MATCH (n) RETURN labels(n) AS l, properties(n) AS v", "MATCH ()-[r]->() RETURN 'r' AS l, properties(r) AS v"} {
			res, err := eng.RunInTxAny(t.Context(), s, nil)
			if err == nil {
				var rows []string
				for res.Next() {
					rows = append(rows, fmt.Sprint(res.Record()))
				}
				sort.Strings(rows)
				out = append(out, strings.Join(rows, "\n"))
				err = res.Err()
				_ = res.Close()
			}
			if err != nil {
				return "error: " + err.Error()
			}
		}
		return strings.Join(out, "\n--\n")
	}
	type split struct{ first, vars, next string }
	cases := make([]split, 0, 128)
	for _, first := range []string{"MATCH (c {i: 1})", "MATCH (c) WHERE c.i = 1", "MATCH (c:A {i: 1})", "MATCH (c {i: 1})-[r]->()"} {
		for _, body := range []string{
			"MATCH (c) SET c.i = 2", "MATCH (c) DETACH DELETE c", "MATCH (c) REMOVE c.i", "MATCH (c) REMOVE c:A", "MATCH (c) SET c = {}", "MATCH (d) WITH d AS c SET c.i = 2",
			"WITH c MATCH (d) WITH d AS c SET c.i = 2", "WITH c SET c.i = 2", "CALL { MATCH (c) SET c.i = 2 }",
		} {
			cases = append(cases, split{first, "c", "CALL { " + body + " } RETURN count(*) AS n"})
		}
		for _, body := range []string{"SET c.i = 2", "REMOVE c.i", "REMOVE c:A", "SET c = {}", "DETACH DELETE c"} {
			cases = append(cases, split{"MATCH (m) WITH collect(m) AS l " + first, "c, l", "FOREACH (c IN l | " + body + ") RETURN count(*) AS n"})
		}
	}
	for _, copied := range []string{
		"SET x = q", "SET x += q", "SET x = coalesce(q, x)", "SET x += CASE WHEN x.n > 0 THEN q END", "SET x = properties(q)", "SET x = q {.*}",
		"MERGE () ON MATCH SET x = q", "MERGE () ON MATCH SET x += coalesce(q, x)", "MERGE (:New) ON CREATE SET x = q ON MATCH SET x = q",
		"MERGE (w:A {j: 1}) ON MATCH SET x = w", "MERGE ()-[:S]->() ON MATCH SET x = q",
	} {
		for _, write := range []string{"REMOVE q.j", "SET q.j = 9", "SET q = {z: 1}", "SET q += {j: null}"} {
			vars := "q, x"
			if strings.Contains(copied, "(w:") {
				vars, write = "q, x, w", strings.Replace(write, "q", "w", 1)
			}
			cases = append(cases, split{"MATCH (q)-[x:S]-()-[]-() " + copied, vars, write + " RETURN count(*) AS n"})
		}
	}
	for _, c := range cases {
		var cells, back []string
		for i, v := range strings.Split(c.vars, ", ") {
			cells = append(cells, v)
			back = append(back, fmt.Sprintf("row[%d] AS %s", i, v))
		}
		apart := c.first + " WITH collect([" + strings.Join(cells, ", ") + "]) AS rows UNWIND rows AS row WITH " + strings.Join(back, ", ") + " " + c.next
		got, want := outcome(c.first+" "+c.next), outcome(apart)
		if strings.HasPrefix(want, "error") {
			t.Fatalf("%s: %s", apart, want)
		}
		if got != want {
			t.Errorf("%s %s\n got  %s\n want %s", c.first, c.next, got, want)
		}
	}
}
