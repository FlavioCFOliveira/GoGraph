package cypher_test

// delete_wal_durability_test.go — regression gate for task #1411.
//
// walMutatorAdapter.RemoveNode was missing the a.tx.RemoveNode(n) call that
// emits the OpRemoveNode frame to the WAL. Across a store reopen the deleted
// node resurrected (ghost) because no tombstone frame existed in the WAL
// and no checkpoint had been written.
//
// Pre-fix: the tests below fail because count(n) is 2 after reopen (both
// nodes survive) and MATCH (n:B) returns 1 row.
// Post-fix: they pass because the deleted node remains tombstoned.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store"
)

// deleteWALEngineRun runs each query to full completion (drain + Close) on
// the engine over st, then reopens st so the caller reads what recovery
// returned. The store's clean close checkpoints, and recovery replays what the
// checkpoint did not cover; either way a missing removal record shows as a
// resurrected node.
func deleteWALEngineRun(t *testing.T, st *portIStore, queries ...string) {
	t.Helper()
	ctx := context.Background()
	for _, q := range queries {
		res, err := st.eng.RunAny(ctx, q, nil)
		if err != nil {
			t.Fatalf("RunAny(%q): %v", q, err)
		}
		for res.Next() { // intentional drain
		}
		if rerr := res.Err(); rerr != nil {
			_ = res.Close()
			t.Fatalf("result error for %q: %v", q, rerr)
		}
		if cerr := res.Close(); cerr != nil {
			t.Fatalf("Close(%q): %v", q, cerr)
		}
	}
	st.Reopen()
}

// TestCypher_DeleteWALDurability_DELETE verifies that a Cypher DELETE
// persists OpRemoveNode to the WAL so the node does not resurrect on reopen.
//
// Sequence:
//
//  1. Open1: CREATE 2 nodes — (:A {name:'keep'}), (:B {name:'gone'})
//  2. Open2 (recovery): MATCH (n:B) DELETE n
//  3. Open3 (recovery): assert count(n)==1, MATCH (n:B) returns 0 rows.
func TestCypher_DeleteWALDurability_DELETE(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})
	ctx := context.Background()

	// open 1: create both nodes.
	deleteWALEngineRun(t, st,
		`CREATE (:A {name:'keep'}), (:B {name:'gone'})`,
	)

	// open 2 (recovery): delete the :B node.
	deleteWALEngineRun(t, st, `MATCH (n:B) DELETE n`)

	// open 3 (recovery): assert the deleted node is gone.
	eng3 := st.eng

	// MATCH (n) RETURN count(n) must equal 1.
	cntRes, err := eng3.RunAny(ctx, `MATCH (n) RETURN count(n) AS c`, nil)
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	rows := collectRecords(t, cntRes)
	if len(rows) != 1 {
		t.Fatalf("count query returned %d rows, want 1", len(rows))
	}
	mustInt(t, "count(n) after DELETE", rows[0]["c"], 1)

	// MATCH (n:B) RETURN n must return 0 rows.
	bRes, err := eng3.RunAny(ctx, `MATCH (n:B) RETURN n`, nil)
	if err != nil {
		t.Fatalf("B-label query: %v", err)
	}
	if n := countRows(t, bRes); n != 0 {
		t.Fatalf("MATCH (n:B) returned %d rows after DELETE, want 0 — ghost node resurrected", n)
	}
}

// TestCypher_DeleteWALDurability_DETACHDELETE verifies the same guarantee for
// DETACH DELETE: the node (and any edges) must not reappear on WAL replay.
func TestCypher_DeleteWALDurability_DETACHDELETE(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})
	ctx := context.Background()

	// open 1: create both nodes and an edge from A to B.
	deleteWALEngineRun(t, st,
		`CREATE (a:A {name:'keep'})-[:REL]->(b:B {name:'gone'})`,
	)

	// open 2 (recovery): detach delete the :B node.
	deleteWALEngineRun(t, st, `MATCH (n:B) DETACH DELETE n`)

	// open 3 (recovery): assert only :A survives and B is gone.
	eng3 := st.eng

	// MATCH (n) RETURN count(n) must equal 1 (only :A remains).
	cntRes, err := eng3.RunAny(ctx, `MATCH (n) RETURN count(n) AS c`, nil)
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	rows := collectRecords(t, cntRes)
	if len(rows) != 1 {
		t.Fatalf("count query returned %d rows, want 1", len(rows))
	}
	mustInt(t, "count(n) after DETACH DELETE", rows[0]["c"], 1)

	// MATCH (n:B) RETURN n must return 0 rows.
	bRes, err := eng3.RunAny(ctx, `MATCH (n:B) RETURN n`, nil)
	if err != nil {
		t.Fatalf("B-label query: %v", err)
	}
	if n := countRows(t, bRes); n != 0 {
		t.Fatalf("MATCH (n:B) returned %d rows after DETACH DELETE, want 0 — ghost node resurrected", n)
	}
}
