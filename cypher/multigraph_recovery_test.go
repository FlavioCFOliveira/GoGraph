package cypher_test

// multigraph_recovery_test.go — regression coverage for the consumer-reported
// "parallel/typed edges collapse to one across recovery" bug.
//
// openCypher is a multigraph model: CREATE of a relationship is additive, so
// two CREATEs of relationships between the same ordered pair must yield two
// relationships — even with different types. The in-memory engine and the
// persistence layer (WAL / snapshot / CSR) already support this, but
// recovery.Open used to rebuild the graph in simple-graph mode, so every
// consumer that recovers from disk (e.g. a CLI where each command reopens the
// store) silently lost all but the last parallel edge. recovery.Open now
// builds the graph with matching the TCK harness.
//
// Layer: short. goleak-clean (engines/graphs are local).

import (
	"context"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func mgWriteCycle(t *testing.T, dir string, snap bool, queries ...string) {
	t.Helper()
	bhWriteCycle(t, dir, snap, queries...)
}

func mgReadTypes(t *testing.T, dir string) []string {
	t.Helper()
	_, eng, closeStore := portIOpenDir(t, dir)
	defer closeStore()
	r, err := eng.RunAny(context.Background(),
		`MATCH (:N {key:'x'})-[r]->(:N {key:'y'}) RETURN type(r) AS t`, nil)
	if err != nil {
		t.Fatalf("read types: %v", err)
	}
	rows := collectRecords(t, r)
	types := make([]string, 0, len(rows))
	for _, row := range rows {
		s, ok := row["t"].(expr.StringValue)
		if !ok {
			t.Fatalf("type(r) is %T, want StringValue", row["t"])
		}
		types = append(types, string(s))
	}
	sort.Strings(types)
	return types
}

func runParallelEdgeReopen(t *testing.T, snap bool) {
	t.Helper()
	dir := t.TempDir()
	// Build the two endpoints and two distinctly-typed parallel edges, each in
	// its own reopen cycle, mirroring a one-command-per-process consumer.
	mgWriteCycle(t, dir, snap, `CREATE (a:N {key:'x'})`)
	mgWriteCycle(t, dir, snap, `CREATE (b:N {key:'y'})`)
	mgWriteCycle(t, dir, snap, `MATCH (a:N {key:'x'}),(b:N {key:'y'}) CREATE (a)-[:USES]->(b)`)
	mgWriteCycle(t, dir, snap, `MATCH (a:N {key:'x'}),(b:N {key:'y'}) CREATE (a)-[:CALLS]->(b)`)

	got := mgReadTypes(t, dir)
	want := []string{"CALLS", "USES"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("parallel typed edges collapsed across reopen (snap=%v): got types %v, want %v",
			snap, got, want)
	}
}

// TestRecovery_ParallelTypedEdges_WAL verifies two distinctly-typed parallel
// edges survive pure WAL-replay recovery as two relationships.
func TestRecovery_ParallelTypedEdges_WAL(t *testing.T) {
	t.Parallel()
	runParallelEdgeReopen(t, false)
}

// TestRecovery_ParallelTypedEdges_Snapshot verifies the same across the
// self-sufficient snapshot recovery path (snapshot + WAL truncate).
func TestRecovery_ParallelTypedEdges_Snapshot(t *testing.T) {
	t.Parallel()
	runParallelEdgeReopen(t, true)
}
