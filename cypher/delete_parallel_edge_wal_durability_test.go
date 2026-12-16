package cypher_test

// delete_parallel_edge_wal_durability_test.go — engine-level WAL durability
// gate for an instance-precise parallel-edge DELETE (rmp #2018).
//
// Whereas the crash-injection proof (store/recovery) drives the low-level
// txn.Store API, this drives the PUBLIC Cypher engine end-to-end: a
// `MATCH ... DELETE r` on a specifically-bound parallel instance must emit a
// durable OpRemoveEdgeByHandle frame (walMutatorAdapter → Tx), so a pure WAL
// replay across a store reopen leaves exactly that instance gone and the
// sibling intact. It reuses deleteWALEngineRun / deleteWALRecOpts from
// delete_wal_durability_test.go.
//
// Pre-fix: no such op kind existed and the removal targeted the first-match
// slot, so replay would retire T1 and leave T2 — the opposite of the intent.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store"
)

// TestCypher_DeleteParallelEdgeInstance_WALDurability creates two distinctly
// typed parallel edges through the engine, deletes the T2 instance, then
// recovers from the WAL twice and asserts the surviving edge is T1 only.
func TestCypher_DeleteParallelEdgeInstance_WALDurability(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})

	// open 1: seed nodes and the two parallel typed edges (T1 first, T2 second).
	deleteWALEngineRun(t, st,
		`CREATE (a:N {key:'x'})`,
		`CREATE (b:N {key:'y'})`,
		`MATCH (a:N {key:'x'}),(b:N {key:'y'}) CREATE (a)-[:T1]->(b)`,
		`MATCH (a:N {key:'x'}),(b:N {key:'y'}) CREATE (a)-[:T2]->(b)`,
	)

	// open 2 (recovery): delete the T2 instance.
	deleteWALEngineRun(t, st,
		`MATCH (:N {key:'x'})-[r:T2]->(:N {key:'y'}) DELETE r`)

	// open 3 (recovery): only the T1 instance may survive.
	eng3 := st.eng
	g3 := st.Graph()

	got := survivingRelTypes(t, eng3)
	if len(got) != 1 || got[0] != "T1" {
		t.Fatalf("after DELETE r:T2 + WAL replay, surviving types = %v, want [T1] (wrong instance durably removed)", got)
	}

	// Belt-and-braces: exactly one adjacency slot survives between the pair.
	if parallel := len(portIHandles(t, g3, keyNode(t, g3, "x"), keyNode(t, g3, "y"))); parallel != 1 {
		t.Fatalf("recovered %d parallel by-handle instances, want 1", parallel)
	}
}
