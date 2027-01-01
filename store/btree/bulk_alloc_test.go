package btree

import (
	"runtime"
	"testing"
	"time"
	"unsafe"
)

// TestBulkLoadScratchPooled guards the BulkLoad half of task 3527: its entry
// scratch, a [maxEditStack]byte captured by the range-over-func loop body,
// moved to the heap, so every load allocated ~4 KiB beyond its bulk state.
// The scratch is now pooled; a load must allocate less than its bulk state
// plus a quarter of one buffer.
func TestBulkLoadScratchPooled(t *testing.T) {
	if scratchRaceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector")
	}
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	// An empty source leaves the tree empty, so the load repeats on the same
	// tree; its cost is the fixed per-load state the scratch belonged to.
	const ops = 64
	for range 8 { // warm the pools
		if err := tr.BulkLoad(ctx, entriesOf(nil, -1, nil)); err != nil {
			t.Fatal(err)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range ops {
		if err := tr.BulkLoad(ctx, entriesOf(nil, -1, nil)); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	per := (after.TotalAlloc - before.TotalAlloc) / ops
	limit := uint64(unsafe.Sizeof(bulk{})) + maxEditStack/4
	if per >= limit {
		t.Fatalf("BulkLoad allocates %d B/op, want < %d (the entry scratch escapes again?)", per, limit)
	}
	t.Logf("BulkLoad: %d B/op (bulk state %d B)", per, unsafe.Sizeof(bulk{}))
}
