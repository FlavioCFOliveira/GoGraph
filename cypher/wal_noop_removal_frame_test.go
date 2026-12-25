package cypher_test

// wal_noop_removal_frame_test.go — rmp #2734 / #3072: a DETACH DELETE of a hub
// holding inbound relationships must be fully durable. The old engine's tests
// that decoded and dropped v3 WAL frames were deleted with that engine (rmp
// #3532): the paged WAL logs page records, not logical ops.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// noopFrameRun executes one write query to completion and returns its Result so
// the caller can read the openCypher side-effect counters.
func noopFrameRun(t *testing.T, eng *cypher.Engine, q string) *cypher.Result {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", q, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close()
		t.Fatalf("RunInTx(%q): iterate: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("RunInTx(%q): close: %v", q, err)
	}
	return res
}

// TestDetachDeleteInboundHub_RecoversEdgeless guards the trap the rmp #2734
// investigation walked into on undirected storage, now removed (rmp #3072):
// a removal frame suppressed as redundant in memory must never be one a replay
// needs. DETACH DELETE of a hub holding eight INBOUND relationships removes
// them all, and recovery must reconstruct an edgeless graph.
func TestDetachDeleteInboundHub_RecoversEdgeless(t *testing.T) {
	t.Parallel()
	st := portINewStore(t, store.Options[string, float64]{})
	eng := st.eng

	noopFrameRun(t, eng, `CREATE (h:Hub {n:'hub'})`)
	for i := range 8 {
		noopFrameRun(t, eng, fmt.Sprintf(`MATCH (h:Hub) CREATE (h)<-[:R]-(:Leaf {i:%d})`, i))
	}
	res := noopFrameRun(t, eng, `MATCH (h:Hub) DETACH DELETE h`)
	if got := res.Counters().RelationshipsDeleted; got != 8 {
		t.Fatalf("relationships-deleted = %d, want 8", got)
	}
	st.Reopen()
	if edges := lpgtest.Size(t, st.Graph()); edges != 0 {
		t.Fatalf("recovery reconstructed %d edges after a DETACH DELETE that removed all 8: "+
			"a removal a replay needs was not durable — that is data loss",
			edges)
	}
}
