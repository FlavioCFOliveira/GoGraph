package cypher_test

// deleted_endpoint_3938_test.go — a write to a relationship whose node the statement has
// deleted does nothing, whatever form the write and the statement have (rmp #3938).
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

func TestDeletedEndpoint_3938(t *testing.T) {
	testfw.Begin(t).Parallel()
	graphAfter := func(stmt string) string {
		part := cypher.NewScope(t)
		defer part.End()
		eng := cypher.NewEngine(lpgtest.StringFloat64(part))
		var out []string
		for _, s := range []string{
			"CREATE (a:A {i: 0}), (b:B {i: 1}), (c:C {i: 2}), (a)-[:R {k: 1}]->(b), (b)-[:S {k: 2}]->(a), (a)-[:T {k: 3}]->(c)", stmt,
			"MATCH (n) RETURN labels(n) AS l, properties(n) AS v", "MATCH ()-[r]->() RETURN type(r) AS l, properties(r) AS v",
		} {
			res, err := eng.RunInTxAny(t.Context(), s, nil)
			if err == nil {
				for res.Next() {
					out = append(out, fmt.Sprint(res.Record()))
				}
				err = res.Err()
				_ = res.Close()
			}
			if err != nil {
				return "error: " + err.Error()
			}
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	for _, match := range []string{"MATCH (a)-[r]-(b:B)", "MATCH (b:B)-[r]->(a)", "MATCH (a)-[r:R]->(b)", "MATCH (b:B)-[r]-(a) WHERE r.k > 0"} {
		for _, del := range []string{"DETACH DELETE b", "DELETE r", "DETACH DELETE a DETACH DELETE b"} {
			want := graphAfter(match + " " + del)
			for _, write := range []string{"SET r = {}", "SET r += {k: 9}", "SET r.k = 9", "REMOVE r.k"} {
				for _, stmt := range []string{
					match + " " + del + " " + write,
					match + " FOREACH (x IN [1] | " + del + " " + write + ")",
					match + " FOREACH (x IN [1, 2] | " + write + " " + del + ")",
					match + " CALL { WITH a, b, r " + del + " " + write + " }",
					"CALL { " + match + " FOREACH (x IN [()-[r]->() | 1] | " + del + " " + write + ") }",
				} {
					if got := graphAfter(stmt); got != want {
						t.Errorf("%s\n got  %s\n want %s", stmt, got, want)
					}
				}
			}
		}
	}
}
