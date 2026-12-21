//go:build gograph_testpoint

package tpoint_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// openWAL opens a write-ahead log in a fresh test directory (on the RAM drive
// when TMPDIR points there) and closes it at test end.
func openWAL(t *testing.T, env *testfw.Env) *wal.Writer {
	t.Helper()
	w, err := wal.Open(filepath.Join(env.TempDir(), "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	env.CloseAfter(w)
	return w
}

// appendFrames appends n small frames.
func appendFrames(t *testing.T, env *testfw.Env, w *wal.Writer, n int) {
	t.Helper()
	for i := range n {
		payload := make([]byte, testfw.IntBetween(env.Rand(), 1, 64))
		payload[0] = byte(i)
		if err := w.Append(payload); err != nil {
			t.Fatalf("Append frame %d: %v", i, err)
		}
	}
}

// TestRecord_WALSync records the test points a real WAL group sync reaches:
// at least wal.sync.pre-datasync, the point between the leader's flush and
// its fsync (store/wal.Writer.leadGroupSyncLocked).
func TestRecord_WALSync(t *testing.T) {
	env := testfw.Begin(t)

	w := openWAL(t, env)
	rec := tpoint.Record()
	tpoint.Install(t, env, rec)
	appendFrames(t, env, w, testfw.IntBetween(env.Rand(), 1, 8))
	if err := w.SyncBuffered(); err != nil {
		t.Fatalf("SyncBuffered: %v", err)
	}
	if got := rec.Names(); !slices.Contains(got, "wal.sync.pre-datasync") {
		t.Fatalf("recorded test points %q lack wal.sync.pre-datasync", got)
	}
}

// TestBarrier_HoldsWALSync holds a WAL group sync at wal.sync.pre-datasync:
// while held, the sync has not returned and nothing it covers is durable;
// after release it completes and the durable position covers every frame.
func TestBarrier_HoldsWALSync(t *testing.T) {
	env := testfw.Begin(t)

	w := openWAL(t, env)
	b := tpoint.Barrier("wal.sync.pre-datasync")
	tpoint.Install(t, env, b)
	appendFrames(t, env, w, testfw.IntBetween(env.Rand(), 1, 8))
	before := w.DurablePos()

	errc := make(chan error, 1)
	go func() { errc <- w.SyncBuffered() }()
	select {
	case <-b.Reached():
	case err := <-errc:
		t.Fatalf("SyncBuffered returned (%v) without reaching wal.sync.pre-datasync", err)
	}
	select {
	case err := <-errc:
		t.Fatalf("SyncBuffered returned (%v) while held at the barrier", err)
	default:
	}
	if got := w.DurablePos(); got != before {
		t.Fatalf("durable position moved from %d to %d while the sync was held before its fsync", before, got)
	}

	b.Release()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("SyncBuffered after release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SyncBuffered did not return 10 s after the barrier was released")
	}
	if got, want := w.DurablePos(), w.InsertPos(); got != want || got <= before {
		t.Fatalf("durable position %d after the sync, want the insert position %d (above %d)", got, want, before)
	}
}
