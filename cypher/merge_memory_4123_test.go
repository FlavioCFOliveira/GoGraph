package cypher

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMergeCountsItsMatches_4123: the matches a MERGE keeps for one input row count for the
// statement. They were outside every limit.
func TestMergeCountsItsMatches_4123(t *testing.T) {
	testfw.Begin(t).Parallel()
	const matches = 12_000
	seed := mem3378Engine(t, &EngineOptions{},
		"CREATE (:H), (:P), (:Q), (:S), (:Z)",
		"MATCH (h:H) UNWIND range(1, 12000) AS i CREATE (h)-[:R]->(:X {c: 1})",
		"MATCH (p:P), (q:Q) UNWIND range(1, 12000) AS i CREATE (p)-[:T]->(q)")
	for name, q := range map[string]string{
		"a node":                 "MERGE (x:X {c: 1}) RETURN count(x) AS n",
		"a node of a row":        "UNWIND [1] AS k MERGE (x:X {c: k}) RETURN count(x) AS n",
		"a pattern":              "MATCH (h:H) MERGE (h)-[r:R]->(x:X) RETURN count(x) AS n",
		"a pattern of new nodes": "MERGE (x:X)<-[r:R]-(h:H) RETURN count(x) AS n",
		"a relationship":         "MATCH (p:P), (q:Q) MERGE (p)-[r:T]->(q) RETURN count(r) AS n",
	} {
		run := func(limit int64) (any, error) {
			e := NewEngineWithOptions(seed.g, EngineOptions{MaxStatementMemory: limit})
			r, err := e.RunInTx(context.Background(), q, nil)
			var n any
			if err == nil {
				for r.Next() {
					n = r.Record()["n"]
				}
				err = errors.Join(r.Err(), r.Close())
			}
			if used := e.memPool.Used(); used != 0 {
				t.Errorf("%s: %d bytes did not come back", name, used)
			}
			return n, err
		}
		if n, err := run(512 << 10); !errors.Is(err, ErrStatementMemoryExceeded) {
			t.Errorf("%s: %v, error %v, want the error of the limit", name, n, err)
		}
		if n, err := run(32 << 20); err != nil || n != expr.IntegerValue(matches) {
			t.Errorf("%s: %v, error %v, want %d", name, n, err, matches)
		}
	}
	// What one input row matched is given back for the next.
	e := NewEngineWithOptions(seed.g, EngineOptions{MaxStatementMemory: 1 << 20})
	for _, q := range []string{
		"UNWIND range(1, 10000) AS k MERGE (s:S) RETURN count(s) AS n",
		"UNWIND range(1, 10000) AS k MERGE (s:S) ON MATCH SET s.k = k RETURN count(s) AS n",
		"MATCH (s:S), (z:Z) UNWIND range(1, 10000) AS k MERGE (s)-[r:ONE]->(z) RETURN count(r) AS n",
		"MATCH (s:S) UNWIND range(1, 10000) AS k MERGE (s)-[r:ONE]->(z:Z) RETURN count(r) AS n",
	} {
		if _, err := mem3378Drain(e.RunInTx(context.Background(), q, nil)); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}
