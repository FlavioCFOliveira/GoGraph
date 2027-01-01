package cypher_test

// delete_and_patterns_4139_test.go — a DELETE and the patterns before and after it (rmp #4139):
// a pattern finds nothing of what an earlier clause deleted, and loses no row by what a later
// clause deletes.
//
// Layer: short.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// rows4139 returns the rows of a statement as text.
func rows4139(res *cypher.Result, err error) (string, error) {
	if err != nil {
		return "", err
	}
	var rows []string
	for res.Next() {
		var row strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&row, "%v ", res.ValueAt(i))
		}
		rows = append(rows, strings.TrimSpace(row.String()))
	}
	slices.Sort(rows)
	return strings.Join(rows, "; "), errors.Join(res.Err(), res.Close())
}

// TestDeleteKeepsTheRowsOfItsPattern_4139: the number of rows of a MATCH is the same with a
// clause after it that deletes what the pattern finds, on whatever row.
func TestDeleteKeepsTheRowsOfItsPattern_4139(t *testing.T) {
	testfw.Begin(t)
	const graph = "CREATE (x1:B {i: 0}), (x2 {i: 1}), (x3:A:B {i: 2}), (x4:B:C {i: 3}), (:Z), (x1)-[:R]->(x1), (x3)-[:R]->(x2), " +
		"(x1)-[:R]->(x2), (x3)-[:R]->(x3), (x3)-[:S]->(x1), (x3)-[:R]->(x2)"
	engines := map[string]*cypher.Engine{
		"serial":   cypher.NewEngine(lpgtest.StringFloat64(t)),
		"parallel": cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{ParallelScanThreshold: 1}),
	}
	for _, eng := range engines {
		mustRun3040(t, eng, graph)
	}
	patterns := []string{
		"MATCH (n)<-[*0..1]-(m)", "MATCH (n)-[*0..1]->(m)", "MATCH (n)-[*0..1]-(m)", "MATCH (n)-[*0]-(m)", "MATCH p = (n)-[*0..1]->(m)",
		"MATCH (n:B)-[*0..1]->(m)", "MATCH (n) MATCH (n)-[*0..1]->(m)", "MATCH (n)-->(m) MATCH (n)-[*0..1]->(q)", "MATCH (n)-->(m)-[*0..1]->(q)",
		"MATCH (m)-->(n)-[*0..1]->(q)", "MATCH (n)-[*0..1]-(m)-[*0..1]-(q)", "MATCH (n)-[rs*0..1]->(m) MATCH (n)-[rs*0..1]->(m)",
		"MATCH (n), (m) MATCH p = shortestPath((n)-[*0..]->(m))", "MATCH (n), (m) MATCH p = allShortestPaths((n)-[*0..]-(m))",
		"MATCH (n), (m) MATCH (n)", "MATCH (n), (m) OPTIONAL MATCH (n)", "MATCH (n), (m) WITH n, m MATCH (n)", "MATCH (n), (m) WITH n, m MATCH (m), (n)",
		"MATCH (n), (m) MATCH (n {i: 2})", "MATCH (n), (m) MATCH (n {i: 2})-->()", "MATCH (n), (m) OPTIONAL MATCH (n)-[*0..1]->(q)",
		"MATCH (n), (m) WHERE EXISTS { (n)-[*0..1]->(m) }", "MATCH (n), (m) WHERE EXISTS { (n) }", "MATCH (n), (m) WHERE (n)-[*0..1]->(m)",
		"MATCH (n)-->(m)", "MATCH ()-[r]->(n), (m)", "MATCH ()-[r]->(n) MATCH ()-[r]->()", "MATCH ()-[r]->(n), (m) WITH r, n, m MATCH ()-[r]->()",
		"MATCH (n), (m) CALL { WITH n MATCH (n) RETURN 1 AS o }", "MATCH (n), (m) CALL { WITH n MATCH (n)-[*0..1]->() RETURN count(*) AS o } WITH n, m, o WHERE o > 0",
		"MATCH (n), (m) WITH n, m, COUNT { (n) } AS o WHERE o > 0", "MATCH (n), (m) WITH n, m, COUNT { (n {i: 2})-[*0..1]->() } AS o WHERE o > 0",
		"MATCH (n), (m) WITH n, m, size([(n)-[*0..1]->(z) | z]) AS o WHERE o > 0",
	}
	for _, pattern := range patterns {
		ends := []string{" DETACH DELETE n", " FOREACH (z IN [n] | DETACH DELETE z)", " WITH *, 1 AS one CALL { WITH n DETACH DELETE n }"}
		if strings.Contains(pattern, "(m") {
			ends = append(ends, " DETACH DELETE m", " DELETE m DETACH DELETE n, m", " SET n.k = 1 DETACH DELETE m")
		}
		if strings.Contains(pattern, "[r]") {
			ends = append(ends, " DELETE r")
		}
		// With an earlier clause that deletes, the patterns over a bound node test it.
		for _, before := range []string{"", "MATCH (z:Z) DETACH DELETE z WITH count(*) AS none "} {
			for name, eng := range engines {
				run := func(q string) (string, error) {
					tx, err := eng.BeginTx(t.Context())
					if err != nil {
						return "", err
					}
					rows, err := rows4139(tx.Exec(q, nil))
					return rows, errors.Join(err, tx.Rollback())
				}
				m := pattern
				if before != "" {
					m = before + strings.Replace(pattern, "WITH n, m", "WITH none, n, m", 1)
				}
				want, err := run(m + " RETURN count(*)")
				if err != nil || want == "0" {
					t.Fatalf("%s: %s, %v", m, want, err)
				}
				for _, end := range ends {
					if got, err := run(m + end + " RETURN count(*)"); err != nil || got != want {
						t.Errorf("%s, %s%s: %s rows, %v, want %s", name, m, end, got, err, want)
					}
				}
			}
		}
	}
}

// TestDeletedNodeWithPropertyMap_4139: a property map, a label or a type over what was deleted
// makes no error: the pattern finds nothing.
func TestDeletedNodeWithPropertyMap_4139(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	for _, c := range []struct {
		del      string
		patterns []string
	}{
		{"DETACH DELETE x", []string{
			"(x {i: 2})", "(x {i: 2})-->(y)", "(x {i: 2})-[*0..1]->(y)", "(x {i: 2})-[*1..2]->(y)", "(y)-->(x {i: 2})", "(y)-[]-(x {i: 2})",
			"(y {i: 3})-->(x {i: 2})", "(x:N {i: 2})-->()", "(x:N)-->()", "(x)-->({i: 3})", "(x)-->(y {i: x.i + 1})", "(x {i: x.i})-->(y)",
			"(x {i: 2})-[:R]->(b)", "(x {i: 2})-[q {v: 1}]->()", "(y {i: 2})-[r]->()", "(z:N {i: 0}), (x {i: 2})",
			"()-[r {v: 1}]->()", "()-[r:R {v: 1}]->()", "(x)-[r {v: 1}]->(b)",
		}},
		{"DELETE r", []string{"()-[r {v: 1}]->()", "()-[r:R {v: 1}]->()", "(x)-[r {v: 1}]->(b)", "(y {i: 2})-[r]->()"}},
	} {
		for _, pattern := range c.patterns {
			reads := []string{
				"MATCH # RETURN count(*)", "OPTIONAL MATCH # WITH x, r, b, 1 AS one MATCH # RETURN count(*)", "RETURN COUNT { MATCH # }", "RETURN COUNT { # }",
				"RETURN EXISTS { MATCH # }", "RETURN size(COLLECT { MATCH # RETURN 1 })", "CALL { WITH x, r, b MATCH # RETURN count(*) AS c } RETURN c",
			}
			if !strings.Contains(pattern, ",") && strings.Contains(pattern, "-") {
				reads = append(reads, "RETURN size([# | 1])", "RETURN size([k IN [1] WHERE EXISTS { # } | k])", "RETURN reduce(s = 0, k IN [1] | s + size([# | k]))")
			}
			if strings.HasPrefix(pattern, "(x {i: 2})") && strings.HasSuffix(pattern, "(y)") {
				reads = append(reads, "MATCH p = shortestPath("+strings.Replace(pattern, "-->", "-[*0..]->", 1)+") RETURN count(*)")
			}
			for _, read := range reads {
				read = strings.ReplaceAll(read, "#", pattern)
				for _, del := range []string{"", c.del} {
					mustRun3040(t, eng, "MATCH (n) DETACH DELETE n")
					mustRun3040(t, eng, "CREATE (:N {i: 0}), (:N {i: 1}), (a:N {i: 2}), (b:N {i: 3}), (a)-[:R {v: 1}]->(b), (b)-[:S {v: 2}]->(a)")
					got, err := rows4139(eng.RunInTx(t.Context(), "MATCH (x:N {i: 2})-[r:R]->(b) "+del+" WITH x, r, b "+read, nil))
					if found := got != "0" && got != "false"; err != nil || found != (del == "") {
						t.Errorf("%q, %s: %s, %v", del, read, got, err)
					}
				}
			}
		}
	}
}
