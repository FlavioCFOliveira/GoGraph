package cypher_test

// noop_handle_removal_3009_test.go — regression gate for rmp #3009: a Cypher
// REMOVE of a property the relationship does not carry also removes it from the
// instance's by-handle bag, and that removal wrote a version when the bag carried
// other keys — so it refused a peer writing another key of the same relationship
// and the durable path logged an OpDelEdgePropertyByHandle frame for nothing.
// Helpers are shared with noop_conflict_stamp_3006_3008_test.go.

import (
	"context"
	"testing"
)

// TestRemoveAbsentRelProperty_NoFalseConflictOnInstance_3009: T1 removes a key r
// does not carry and stays open; a peer then sets another property of the same
// relationship and commits. The peer must succeed, and so must T1.
func TestRemoveAbsentRelProperty_NoFalseConflictOnInstance_3009(t *testing.T) {
	t.Parallel()
	for engName, open := range noopStampEngines() {
		t.Run(engName, func(t *testing.T) {
			t.Parallel()
			eng := open(t)
			relRemovalSetup3006(t, eng)
			t1, err := eng.BeginTx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			noopStampExec(t, t1, removeAbsent3006)
			if err := noopStampAuto(eng, "MATCH (:Item {id:0})-[r:R]->() SET r.p = 2"); err != nil {
				_ = t1.Rollback()
				t.Fatalf("peer write of the same relationship beside an open removal of an absent key: %v", err)
			}
			if err := t1.Commit(); err != nil {
				t.Fatalf("T1 commit: %v", err)
			}
		})
	}
}
