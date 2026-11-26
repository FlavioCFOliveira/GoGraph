package checkpoint

// capture_release_test.go — the in-memory capture image must be unreachable
// while the published snapshot is verified (rmp #3144).
//
// Layer: short.

import (
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/gcgate"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// releaseProbeBackend is the production backend with two probes: a cleanup on
// every capture it hands out, which runs only once the capture is unreachable,
// and a verification that records whether that cleanup had run.
type releaseProbeBackend struct {
	osSnapshotBackend[string, int64]
	released    atomic.Bool
	captured    atomic.Int32
	verifySawIt atomic.Int32 // 1 released, 2 still referenced
}

func (b *releaseProbeBackend) CaptureGraph(cs *csr.CSR[int64], g *lpg.Graph[string, int64], codec txn.Codec[string], wcodec txn.WeightCodec[int64], at *lpg.Snapshot) (*snapshot.Capture[int64], error) {
	capt, err := b.osSnapshotBackend.CaptureGraph(cs, g, codec, wcodec, at)
	if err == nil {
		b.released.Store(false)
		b.captured.Add(1)
		// The cleanup's argument is the flag, never the capture, so the probe
		// itself keeps nothing reachable.
		runtime.AddCleanup(capt, func(f *atomic.Bool) { f.Store(true) }, &b.released)
	}
	return capt, err
}

func (b *releaseProbeBackend) VerifySnapshotReadable(snapDir string, codec txn.Codec[string]) error {
	// The checkpointer forces a collection before it verifies, so a capture
	// that is no longer referenced has already been found unreachable. Its
	// cleanup runs on the runtime's cleanup goroutine shortly after; allow it
	// a bounded moment to do so, without collecting here — the collection that
	// matters is the checkpointer's own.
	deadline := time.Now().Add(2 * time.Second)
	for !b.released.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if b.released.Load() {
		b.verifySawIt.Store(1)
	} else {
		b.verifySawIt.Store(2)
	}
	return b.osSnapshotBackend.VerifySnapshotReadable(snapDir, codec)
}

// TestCheckpoint_CaptureImageReleasedBeforeVerify is the regression gate for
// rmp #3144: the capture, the whole serialised snapshot in memory (2.3 GiB on
// the audited store), must be unreachable by the time the published snapshot is
// read back, so the verification does not run on top of it. It fails if
// anything still references the capture during the verification, and if the
// checkpointer stops forcing the collection that frees it before verifying.
// The collection is forced only on a live heap of at least
// gcgate.CheckpointThreshold (rmp #3175), so the test holds one.
func TestCheckpoint_CaptureImageReleasedBeforeVerify(t *testing.T) {
	holdLiveHeapAtLeast(t, gcgate.CheckpointThreshold)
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
	probe := &releaseProbeBackend{}
	var unusedMu sync.Mutex
	cp := New[string, int64](Config{Dir: dir}, g, w, &unusedMu,
		WithCommitSerialiser[string, int64](st.RunUnderCommitLock),
		WithMapperCodec[string, int64](st.Codec()),
		WithSnapshotFS[string, int64](probe),
	)
	if err := cp.RunCheckpoint(); err != nil {
		t.Fatalf("RunCheckpoint: %v", err)
	}
	if probe.captured.Load() != 1 {
		t.Fatalf("captures = %d, want 1", probe.captured.Load())
	}
	switch probe.verifySawIt.Load() {
	case 0:
		t.Fatal("the checkpoint never verified the published snapshot")
	case 2:
		t.Fatal("the capture image was still referenced while the published snapshot was verified")
	}
}
