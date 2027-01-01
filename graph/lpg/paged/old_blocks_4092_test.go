package paged_test

// A file system that shows old blocks where a file grew breaks assumption A3 of the storage
// format (§14.8). The open may refuse the store then; it must not drop a commit (rmp #4092).

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// freeCopy4092 gives the disk the blocks of all that is on it, as those of a removed file.
func freeCopy4092(t *testing.T, d *simdisk.Disk, path string) {
	t.Helper()
	img := d.Snapshot()
	f, err := d.OpenFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range slices.Sorted(maps.Keys(img)) {
		for b := range slices.Chunk(img[p], 4096) {
			if len(b) < 4096 || bytes.Count(b, []byte{0}) == len(b) {
				continue
			}
			if _, err := f.Write(b); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(f.Close(), d.Remove(path)); err != nil {
		t.Fatal(err)
	}
}

// TestOldBlocksNeverDropACommit: the power fails in an fsync, any part of the unsynced sectors is
// written, and where the files grew there are old blocks of this very store.
func TestOldBlocksNeverDropACommit(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	r := env.Rand()
	refused, opened, stale := 0, 0, int64(0)
	for range testfw.AtLeast(r, 40) {
		d, dir := disk4044(t, env)
		d.SetOutcome(simdisk.OutcomeStaleBlocks, true)
		l := newLife3992(env.Fork(), 0, nil)
		o, err := l.open(ctx, d, dir)
		if err != nil {
			t.Fatal(err)
		}
		var acked, tried int64
		commit := func(n int) {
			for range n {
				tried++
				if err := set3992(ctx, o.Paged(), tried); err != nil {
					return
				}
				if !l.dead.Load() {
					acked = tried
				}
			}
		}
		commit(1 + r.IntN(3))
		if r.IntN(2) == 0 {
			if err := o.Paged().Components().Checkpoint.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
		}
		freeCopy4092(t, d, filepath.Join(filepath.Dir(dir), "gone"))
		left := 1 + r.IntN(4)
		l.c.FailOnSerial(func(op faultfs.Op) error {
			if l.dead.Load() && op.Kind != faultfs.KindClose {
				return errDied3992
			}
			if op.Kind != faultfs.KindSync {
				return nil
			}
			left--
			if left == 0 {
				share := r.IntN(4)
				l.dead.Store(true)
				d.CrashHostSectors(func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(4) > 0 })
				return errDied3992
			}
			return nil
		})
		commit(6)
		if !l.dead.Load() {
			t.Fatal("six commits made fewer than four fsyncs")
		}
		bury3992(o)
		stale += d.OutcomeCount(simdisk.OutcomeStaleBlocks)

		l = newLife3992(env.Fork(), 0, nil)
		if o, err = l.open(ctx, d, dir); err != nil {
			refused++
			if damage := new(wal.LogDamageError); !errors.As(err, &damage) && !errors.Is(err, store.ErrCorruption) {
				t.Errorf("the open failed with %v, want a refusal for damage", err)
			}
			continue
		}
		opened++
		if v, err := get3992(ctx, o.Paged()); err != nil || v < acked || v > tried {
			t.Errorf("the store holds %d, %v; %d was acknowledged, %d tried", v, err, acked, tried)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	}
	t.Logf("%d refused, %d opened, %d old blocks", refused, opened, stale)
	if opened == 0 || stale == 0 {
		t.Error("the test proves nothing")
	}
}
