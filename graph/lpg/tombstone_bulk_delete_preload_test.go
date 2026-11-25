package lpg

import "testing"

// TestBuildDeleteGraph_PreloadIsExact pins the precondition the bulk-delete
// benchmark's preload relies on: once buildDeleteGraph returns, no node carries
// a life record and the committed tombstone count equals the stored one.
//
// Without the sweep before RestoreTombstones, the birth records AddNode leaves
// are reclaimed by the asynchronous vacuum at an unpredictable moment, and every
// preloaded node still carrying one reads as alive at the newest committed
// state, so the count fell short by a varying number (19048..19991 of 20000
// over 10 benchmark runs).
//
// Layer: short.
func TestBuildDeleteGraph_PreloadIsExact(t *testing.T) {
	const preloaded = 2_000
	g, live := buildDeleteGraph(t, preloaded)
	if n := g.nodeLifeActive.Load(); n != 0 {
		t.Fatalf("%d node life records survive the preload", n)
	}
	if got, stored := g.TombstoneCount(), g.TombstoneCountStored(); got != preloaded || stored != preloaded {
		t.Fatalf("TombstoneCount = %d, stored %d, want %d", got, stored, preloaded)
	}
	for _, key := range live {
		if err := g.RemoveNode(key); err != nil {
			t.Fatalf("RemoveNode(%q): %v", key, err)
		}
	}
	if got := g.TombstoneCount(); got != preloaded+bulkDeleteBatch {
		t.Fatalf("TombstoneCount after the batch = %d, want %d", got, preloaded+bulkDeleteBatch)
	}
}
