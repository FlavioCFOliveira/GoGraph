package store_test

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestDamagedCheckpointRecordIsKept: a store was closed, and one bit of the length of the
// last frame of its log, the CHECKPOINT record that the control file names, is flipped.
// The open refuses the store and leaves every byte, because a repair needs them; it once
// took the frame for an interrupted write, cut it off, and refused the store afterwards.
func TestDamagedCheckpointRecordIsKept(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "s")
	o, err := store.OpenPaged(dir, mixedOptions(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	walPath := filepath.Join(dir, "wal")
	lg, err := wal.OpenLogWithOptions(walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var last wal.Frame
	for f := range lg.Frames() {
		last = f
	}
	no, end := lg.TailSegment()
	if err := lg.TailError(); err != nil {
		t.Fatal(err)
	}
	seg := wal.SegmentPath(walPath, no)
	b, err := os.ReadFile(seg) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	at := int(end) - wal.FrameSize(last)
	if got := binary.LittleEndian.Uint32(b[at+8:]); int(got) != len(last.Payload) {
		t.Fatalf("the last frame is not at %d", at)
	}
	bit := env.Rand().IntN(30)
	b[at+8+bit/8] ^= 1 << (bit % 8)
	if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	before := tree3996(t, dir)
	_, err = store.OpenPaged(dir, mixedOptions(), nil)
	var damage *store.LogDamageError
	if !errors.Is(err, store.ErrUncleanRecovery) || !errors.As(err, &damage) || damage.Rule != wal.RuleProved {
		t.Fatalf("bit %d of the length flipped: open = %v, want damage proved by the control file", bit, err)
	}
	requireSame3996(t, before, tree3996(t, dir))
}
