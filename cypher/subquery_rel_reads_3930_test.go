package cypher_test

// subquery_rel_reads_3930_test.go — a subquery that matches a relationship of the outer
// row again reads its type and its properties, whatever else the expression reads of it
// (rmp #3930).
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

// TestSubqueryReadsOfOuterEntity_3930 compares each subquery beside a scalar read of the
// outer variable, always true, with the subquery alone over a row that holds the whole
// entity, which the statement returns.
func TestSubqueryReadsOfOuterEntity_3930(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	run := func(stmt string) string {
		res, err := eng.RunInTxAny(t.Context(), stmt, nil)
		if err != nil {
			return "error: " + err.Error()
		}
		defer func() { _ = res.Close() }()
		var rows []string
		for res.Next() {
			rows = append(rows, fmt.Sprint(res.Record()["v"]))
		}
		if err := res.Err(); err != nil {
			return "error: " + err.Error()
		}
		sort.Strings(rows)
		return strings.Join(rows, " ")
	}
	if got := run("CREATE (a:A {i: 0, k: 1}), (b:B {i: 1, k: 2, j: 1}), (a)-[:R {i: 0, k: 1}]->(b), (b)-[:S {i: 1, j: 2}]->(a), (a)-[:S {i: 2}]->(a)"); got != "" {
		t.Fatal(got)
	}
	reads := []string{"id(x) >= 0", "x.k IS NULL OR x.k > 0", "x.i >= 0", "x = x", "keys(x) <> []", "id(x) >= 0 AND x.i >= 0"}
	for _, kind := range []struct {
		outer  string
		reads  []string
		bodies []string
	}{
		{
			"MATCH ()-[x]->()", append([]string{"type(x) <> ''", "startNode(x) IS NOT NULL", "endNode(x) IS NOT NULL"}, reads...),
			[]string{
				"MATCH ()-[x {i: 1}]->()", "MATCH ()-[x:S]->()", "MATCH ()-[x:S {i: 2}]->()", "MATCH (c)-[x]->(c)", "MATCH (:B)-[x]->()",
				"MATCH ()-[x {i: c.i}]-(c)", "MATCH ()-[x {i: c.k}]-()-[]-(c)", "MATCH (c) MATCH ()-[x {k: c.k}]->()",
				"MATCH ()-[x]->(c) WHERE x.i = c.k", "MATCH ()-[x]->() WHERE type(x) = 'S'", "MATCH ()-[y {i: x.i}]->()", "MATCH (a), (b) WHERE (a)-[x {i: 1}]->(b)",
				"MATCH p = ()-[x]->() WHERE length(p) = 1 AND x.j = 2",
			},
		},
		{
			"MATCH (x)", append([]string{"x:A OR x:B", "labels(x) <> []"}, reads...),
			[]string{
				"MATCH (x {i: 1})", "MATCH (x:B)", "MATCH (x {i: c.i})--(c)", "MATCH (x {k: c.k})-[]-()-[]-(c)", "MATCH (c {k: x.k})",
				"MATCH (x)-[]->(c) WHERE x.i < c.i", "MATCH (c) WHERE (x {i: c.i})-->()", "MATCH (x)-[r {i: x.i}]->()",
			},
		},
	} {
		for _, body := range kind.bodies {
			want := run(kind.outer + " WITH x, EXISTS { " + body + " } AS e, COUNT { " + body + " } AS c WHERE e RETURN x.i + c * 10 AS v")
			if want == "" || strings.HasPrefix(want, "error") {
				t.Fatalf("%s: the subquery alone gives %q", body, want)
			}
			for _, read := range kind.reads {
				for _, stmt := range []string{
					kind.outer + " WHERE (" + read + ") AND EXISTS { " + body + " } WITH x, COUNT { " + body + " } AS c RETURN x.i + c * 10 AS v",
					kind.outer + " WHERE EXISTS { " + body + " } AND (" + read + ") WITH x, COUNT { " + body + " } AS c RETURN x.i + c * 10 AS v",
					kind.outer + " WITH x, CASE WHEN " + read + " THEN COUNT { " + body + " } END AS c WHERE c > 0 RETURN x.i + c * 10 AS v",
				} {
					if got := run(stmt); got != want {
						t.Errorf("%s\n  got  %s\n  want %s", stmt, got, want)
					}
				}
			}
		}
	}
}
