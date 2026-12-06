package gcgate

// gcgate_test.go — the gate collects at or above its threshold and never below
// it (rmp #3175).
//
// Layer: short. Not parallel: the assertions count the process's forced
// collections, which a concurrent test could also force.

import (
	"runtime"
	"testing"
)

func forcedGCs() uint32 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.NumForcedGC
}

func TestCollectIfLiveAtLeast_CollectsOnlyAtOrAboveTheThreshold(t *testing.T) {
	runtime.GC() // establishes a fresh live-heap reading
	live := LiveHeap()
	if live == 0 {
		t.Fatal("LiveHeap = 0 after a collection; /gc/heap/live:bytes is not reported")
	}

	before := forcedGCs()
	if CollectIfLiveAtLeast(live + 1<<30) {
		t.Fatal("collected with the live heap 1 GiB below the threshold")
	}
	if got := forcedGCs() - before; got != 0 {
		t.Fatalf("forced collections below the threshold = %d, want 0", got)
	}

	before = forcedGCs()
	if !CollectIfLiveAtLeast(1) {
		t.Fatal("did not collect with the live heap above the threshold")
	}
	if !CollectIfLiveAtLeast(0) {
		t.Fatal("did not collect with a zero threshold")
	}
	if got := forcedGCs() - before; got != 2 {
		t.Fatalf("forced collections at or above the threshold = %d, want 2", got)
	}
}

// TestLiveHeap_AllocatesAtMostTheSample bounds the read's cost: metrics.Read
// makes its one-element sample escape (one 48-byte allocation), which is
// negligible against the checkpoint that reads it five times.
func TestLiveHeap_AllocatesAtMostTheSample(t *testing.T) {
	if n := testing.AllocsPerRun(100, func() { _ = LiveHeap() }); n > 1 {
		t.Fatalf("LiveHeap allocates %.0f times per call, want at most 1", n)
	}
}
