package cypher_test

// null_endpoint_3928_test.go — a relationship at a null node is an error, never one that is
// missing in silence (rmp #3928).
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNullEndpoint_3928 runs each statement and checks its error and that it leaves nothing.
// Neo4j 5.26.35 raises for each of the first seven.
func TestNullEndpoint_3928(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	run := func(stmt string) (rows int, err error) {
		res, err := eng.RunInTxAny(t.Context(), stmt, nil)
		if err != nil {
			return 0, err
		}
		for res.Next() {
			rows++
		}
		err = res.Err()
		if cerr := res.Close(); err == nil {
			err = cerr
		}
		return rows, err
	}
	const null = "OPTIONAL MATCH (n:Nope) "
	for _, stmt := range []string{
		null + "CREATE (n)-[r:R]->(b:B) RETURN n, r, b",
		null + "CREATE (:A)-[r:R]->(n) RETURN r",
		null + "MERGE (n)-[r:R]->(:B) RETURN r",
		null + "CREATE (b:B) MERGE (b)-[r:R]->(n) RETURN r",
		null + "CREATE (b:B) MERGE (b)-[r:R]-(n) RETURN r",
		null + "MERGE (n)-[r:R]->(n) RETURN r",
		null + "CREATE (b:B) MERGE (b)-[:R]->(c)-[:R]->(n) RETURN c",
		null + "CREATE (b:B)<-[:R]-(n)",
		null + "CREATE (b:B) MERGE (n)-[:R]->(b)",
		null + "WITH n AS m CREATE (m)-[:R]->(:B)",
		null + "FOREACH (x IN [1] | CREATE (n)-[:R]->(:B))",
		null + "CALL { WITH n CREATE (n)-[:R]->(:B) }",
		"CREATE (b:B) WITH b, null AS n CREATE (b)-[:R]->(n)",
	} {
		if _, err := run(stmt); err == nil || !strings.Contains(err.Error(), "ArgumentError") || !strings.Contains(err.Error(), "is null") {
			t.Errorf("%s: error %v, want an ArgumentError that names a null node", stmt, err)
		}
		if rows, err := run("MATCH (x) RETURN x"); err != nil || rows != 0 {
			t.Fatalf("%s left %d nodes (error %v), want none", stmt, rows, err)
		}
	}
	// No row, no relationship and no error.
	if _, err := run("MATCH (n:Nope) CREATE (n)-[:R]->(:B)"); err != nil {
		t.Errorf("CREATE over no row: %v", err)
	}
}
