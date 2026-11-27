package checkpoint

// forced_gc_threshold_test.go — a checkpoint forces its collections only on a
// live heap of at least gcgate.CheckpointThreshold (rmp #3175, refining
// rmp #3144).
//
// Layer: short. Not parallel: the assertions count the process's forced
// collections, which a concurrent test could also force.

import (
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/gcgate"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// checkpointForcedGCs is the number of collections one checkpoint forces on a
// large heap: four at the capture's component boundaries
// (snapshot.captureBoundary) and one before the readback.
const checkpointForcedGCs = 5

// holdLiveHeapAtLeast keeps a pointer-free ballast of n bytes reachable until
// the test ends and collects once, so the runtime's live-heap reading covers
// it. Fresh pages are never touched, so the ballast costs address space rather
// than resident memory.
func holdLiveHeapAtLeast(t *testing.T, n int) {
	t.Helper()
	ballast := make([]byte, n)
	t.Cleanup(func() { runtime.KeepAlive(ballast) })
	runtime.GC()
	if live := gcgate.LiveHeap(); live < uint64(n) {
		t.Fatalf("live heap %d after holding a %d-byte ballast", live, n)
	}
}

// newSmallCheckpointer builds a 64-edge string-keyed store and its checkpointer.
func newSmallCheckpointer(t *testing.T, opts ...Option[string, int64]) *Checkpointer[string, int64] {
	t.Helper()
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("wal.Close: %v", err)
		}
	})
	g := lpg.New[string, int64](adjlist.Config{})
	st := txn.NewStoreWithOptions[string, int64](g, w, txn.Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	})
	tx := st.Begin()
	for i := range 64 {
		src, dst := string(rune('a'+i%26))+string(rune('a'+i/26)), string(rune('A'+i%26))
		if err := tx.AddEdge(src, dst, int64(i)); err != nil {
			t.Fatal(err)
		}
		if err := tx.SetNodeProperty(src, "p", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var unusedMu sync.Mutex
	opts = append([]Option[string, int64]{
		WithCommitSerialiser[string, int64](st.RunUnderCommitLock),
		WithMapperCodec[string, int64](st.Codec()),
	}, opts...)
	return New[string, int64](Config{Dir: dir}, g, w, &unusedMu, opts...)
}

// forcedGCsDuring returns the collections forced while one checkpoint ran.
func forcedGCsDuring(t *testing.T, cp *Checkpointer[string, int64]) uint32 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := cp.RunCheckpoint(); err != nil {
		t.Fatalf("RunCheckpoint: %v", err)
	}
	runtime.ReadMemStats(&after)
	return after.NumForcedGC - before.NumForcedGC
}

// TestCheckpoint_ForcedCollectionsFollowTheLiveHeap pins both sides of the
// threshold: a small heap skips every forced collection (their fixed cost
// bounds nothing there), and a heap at the threshold keeps all five, which is
// the rmp #3144 peak bound for large stores.
func TestCheckpoint_ForcedCollectionsFollowTheLiveHeap(t *testing.T) {
	t.Run("small heap skips", func(t *testing.T) {
		cp := newSmallCheckpointer(t)
		runtime.GC()
		if live := gcgate.LiveHeap(); live >= gcgate.CheckpointThreshold {
			t.Fatalf("precondition: live heap %d is not below the threshold %d", live, gcgate.CheckpointThreshold)
		}
		if got := forcedGCsDuring(t, cp); got != 0 {
			t.Fatalf("forced collections on a small heap = %d, want 0", got)
		}
	})
	t.Run("large heap collects", func(t *testing.T) {
		cp := newSmallCheckpointer(t)
		holdLiveHeapAtLeast(t, gcgate.CheckpointThreshold)
		if got := forcedGCsDuring(t, cp); got < checkpointForcedGCs {
			t.Fatalf("forced collections on a heap at the threshold = %d, want at least %d", got, checkpointForcedGCs)
		}
	})
}
