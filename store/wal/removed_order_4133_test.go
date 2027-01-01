package wal_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestSegmentsRemovedInAnyOrder: the power fails after a checkpoint has removed the segments below it
// and before the fsync of their directory. Any of them can be back, an older one without the
// next. The log is read to its last acknowledged record, and another writer goes on with it, to a
// checkpoint that ends in the same way (rmp #4133).
func TestSegmentsRemovedInAnyOrder(t *testing.T) {
	env := testfw.Begin(t)
	path := tailDir + "/wal"
	var unordered int64
	for range 24 { // each leaves a gap in one of four cases, twice
		d, _, _ := lose4050(t, env.Rand(), 0, false)
		d.SetDirSyncFaultLoses(false) // the crash decides which removals are there
		for next := uint64(100); next < 300; next += 100 {
			w, err := wal.OpenFSWithOptions(d.WALFS(), path, tailOpts)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			for n := next; n < next+recs4050; n++ { // two rollovers
				if err := add4050(w, n); err != nil {
					t.Fatal(err)
				}
			}
			p0, err := w.BeginCheckpoint()
			if err != nil {
				t.Fatal(err)
			}
			if err := w.MarkCheckpoint(p0, p0); err != nil {
				t.Fatal(err)
			}
			last := next + recs4050
			if err := add4050(w, last); err != nil {
				t.Fatal(err)
			}
			d.ArmDirSyncFaultForPath(wal.SegmentDir(path))
			if _, err := w.ReclaimSegments(); err == nil {
				t.Fatal("the fsync after the removals did not fail")
			}
			d.CrashHost()
			_ = w.Close() // the dead machine
			if got := numbers4050(t, d); len(got) == 0 || got[len(got)-1] != last {
				t.Fatalf("the log holds %v, want %d last", got, last)
			}
		}
		unordered += d.OutcomeCount(simdisk.OutcomeSegmentNames)
	}
	if unordered == 0 {
		t.Error("no removal was lost before one that was kept")
	}
}
