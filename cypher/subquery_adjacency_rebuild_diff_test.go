package cypher

// subquery_adjacency_rebuild_diff_test.go — the freshness half of rmp #2646: a
// correlated subquery inside a writing statement sees the relationships the
// same statement created in an earlier clause, whether its hop runs incoming or
// forward.
//
// (The rebuild-counter verdicts of #2646 measured the deleted in-memory
// engine's CSR-pair cache and were removed with it, rmp #3532.)

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// buildRebuildFixture builds an n-node graph with exactly one outgoing :R
// relationship per node.
func buildRebuildFixture(tb testing.TB, n int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	eng := NewEngine(g)
	ctx := context.Background()
	for i := 0; i < n; i++ {
		if _, err := eng.RunAny(ctx, fmt.Sprintf(`CREATE (:P {sid:%d})`, 100000+i), nil); err != nil {
			tb.Fatalf("fixture node %d: %v", i, err)
		}
	}
	for i := 0; i < n; i++ {
		q := fmt.Sprintf(`MATCH (a:P {sid:%d}), (b:P {sid:%d}) CREATE (a)-[:R]->(b)`,
			100000+i, 100000+((i+7)%n))
		if _, err := eng.RunAny(ctx, q, nil); err != nil {
			tb.Fatalf("fixture rel %d: %v", i, err)
		}
	}
	return g
}

// TestSubqueryAdjacencyRebuild_WritePathStaysUncached warms the engine at an
// epoch with no :Z relationship, then runs one statement that creates the :Z
// relationships and, in a later clause, asks EXISTS about them. Served a stale
// adjacency the answer is 0; read freshly it is the node count — an oracle
// whose two outcomes cannot be confused.
func TestSubqueryAdjacencyRebuild_WritePathStaysUncached(t *testing.T) {
	t.Parallel()
	const n = 4
	ctx := context.Background()
	want := fmt.Sprintf("map[c:%d]", n)
	run := func(e *Engine, q string) []string {
		t.Helper()
		res, err := e.RunAny(ctx, q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var got []string
		for res.Next() {
			got = append(got, fmt.Sprint(res.Record()))
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: Err: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: Close: %v", q, err)
		}
		return got
	}

	e := NewEngine(buildRebuildFixture(t, n))
	run(e, `MATCH (a:P)-[:R]->(b:P) RETURN a.sid`) // warm at the pre-:Z epoch
	if got := run(e, `MATCH (a:P) CREATE (a)-[:Z]->(a) WITH a WHERE EXISTS { MATCH (a)<-[:Z]-(:P) } RETURN count(*) AS c`); len(got) != 1 || got[0] != want {
		t.Errorf("STALE ADJACENCY SERVED TO A WRITE STATEMENT: got %v, want [%s]; "+
			"the subquery did not observe the :Z edges its own statement created", got, want)
	}

	// The forward form, on a fresh fixture: the same answer (rmp #2883).
	e2 := NewEngine(buildRebuildFixture(t, n))
	if got := run(e2, `MATCH (a:P) CREATE (a)-[:Z]->(a) WITH a WHERE EXISTS { MATCH (a)-[:Z]->(:P) } RETURN count(*) AS c`); len(got) != 1 || got[0] != want {
		t.Errorf("forward form: got %v, want [%s]", got, want)
	}
}
