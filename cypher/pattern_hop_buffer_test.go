package cypher

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPatternHopBuffer_NestedHops runs patterns whose hops are live at the same
// time — several hops of one pattern, and a comprehension evaluated for each match
// of another — against the same count written as MATCH. The hops share one
// candidate buffer (rmp #3535, #3569), which must grow under a live hop without
// changing the candidates that hop still has to try.
func TestPatternHopBuffer_NestedHops(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rng := env.Rand()
	e := NewEngine(lpgtest.StringFloat64(t))
	const nodes = 12
	runWrite(t, e, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {i: i})", nodes-1))
	var pairs strings.Builder
	for n := range 40 {
		if n > 0 {
			pairs.WriteByte(',')
		}
		fmt.Fprintf(&pairs, "[%d,%d]", rng.IntN(nodes), rng.IntN(nodes)*rng.IntN(2)) // node 0 is a hub
	}
	for _, typ := range []string{"K", "L"} {
		runWrite(t, e, fmt.Sprintf("UNWIND [%s] AS p MATCH (a:N {i: p[0]}), (b:N {i: (p[1] + p[0]) %% %d}) CREATE (a)-[:%s]->(b)", pairs.String(), nodes, typ))
	}
	for _, tc := range []struct{ pattern, match string }{
		{"MATCH (a:N) RETURN a.i AS i, size([(a)-[:K]->(b)<-[:L]-(c:N)-[:K]-(d) | d.i]) AS n",
			"MATCH (a:N) OPTIONAL MATCH (a)-[:K]->(b)<-[:L]-(c:N)-[:K]-(d) RETURN a.i AS i, count(d) AS n"},
		{"MATCH (a:N) RETURN a.i AS i, reduce(s = 0, x IN [(a)-[:K]->(b) | size([(b)<-[:L]-(c)-[:K]->(d) | d.i])] | s + x) AS n",
			"MATCH (a:N) OPTIONAL MATCH (a)-[:K]->(b) OPTIONAL MATCH (b)<-[:L]-(c)-[:K]->(d) RETURN a.i AS i, count(d) AS n"},
		{"MATCH (a:N), (z:N) WHERE (a)-[:K]->()<-[:L]-(:N)-[:K]-(z) RETURN a.i AS i, count(z) AS n",
			"MATCH (a:N)-[:K]->()<-[:L]-(:N)-[:K]-(z:N) RETURN a.i AS i, count(DISTINCT z) AS n"},
	} {
		got := queryRows(t, e, tc.pattern+" ORDER BY i")
		want := queryRows(t, e, tc.match+" ORDER BY i")
		if strings.Join(got, ";") != strings.Join(want, ";") {
			t.Errorf("%s:\n got %v\nwant %v", tc.pattern, got, want)
		}
	}
}

// queryRows is [bsiRun] failing the test on an error.
func queryRows(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	rows, err := bsiRun(t, e, q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if len(rows) == 0 {
		t.Fatalf("%s returned no row", q)
	}
	return rows
}
