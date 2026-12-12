package pagecache

import (
	"testing"
	"testing/quick"
)

func TestDirtyTable(t *testing.T) {
	_, ft := smallTable(t, 4)
	if _, ok := ft.MinRecLSN(); ok {
		t.Fatal("MinRecLSN on a clean table")
	}
	if !ft.MarkDirty(1, 500) {
		t.Fatal("first MarkDirty reported dirty")
	}
	if ft.MarkDirty(1, 400) {
		t.Fatal("second MarkDirty reported clean")
	}
	if r, ok := ft.RecLSN(1); !ok || r != 500 {
		t.Fatalf("recLSN = %d, %v; want the first dirtying position 500", r, ok)
	}
	ft.MarkDirty(3, 300)
	if m, ok := ft.MinRecLSN(); !ok || m != 300 {
		t.Fatalf("MinRecLSN = %d, %v", m, ok)
	}
	var seen []uint32
	for f, r := range ft.DirtyFrames() {
		seen = append(seen, f)
		if want, _ := ft.RecLSN(f); r != want {
			t.Fatalf("DirtyFrames frame %d recLSN %d, want %d", f, r, want)
		}
	}
	if len(seen) != 2 || seen[0] != 1 || seen[1] != 3 {
		t.Fatalf("DirtyFrames = %v", seen)
	}
	for f := range ft.DirtyFrames() {
		_ = f
		break // early stop must not panic
	}
	v := ft.VersionOf(3)
	if !ft.CleanIfUnchanged(3, v) {
		t.Fatal("clean refused on an unchanged frame")
	}
	if _, ok := ft.RecLSN(3); ok {
		t.Fatal("frame still dirty after clean")
	}
	if !ft.CleanIfUnchanged(3, v) {
		t.Fatal("clean of a clean frame reported failure")
	}
	if m, _ := ft.MinRecLSN(); m != 500 {
		t.Fatalf("MinRecLSN = %d after cleaning frame 3", m)
	}
}

// TestRecLSNReDirtyDuringWriteBack forces the lost-dirty interleaving (3390
// C7, FINDING 4220) at the frame-table level: a write-back captures the
// version, a writer then re-dirties the frame under X, and the write-back's
// clean must fail, leaving the earlier recLSN, which is no later than the new
// change's position.
func TestRecLSNReDirtyDuringWriteBack(t *testing.T) {
	_, ft := smallTable(t, 1)
	bindFrame(t, ft, 0, bA)
	ft.ExclusiveTryAcquire(0)
	ft.MarkDirty(0, 100)
	ft.ExclusiveRelease(0)

	ft.SharedTryAcquire(0)
	v := ft.VersionOf(0) // write-back copy under S
	ft.SharedRelease(0)

	ft.ExclusiveTryAcquire(0) // the re-dirtying change, first record at 250
	if ft.MarkDirty(0, 250) {
		t.Fatal("re-dirty of a dirty frame replaced its recLSN")
	}
	ft.ExclusiveRelease(0)

	if ft.CleanIfUnchanged(0, v) {
		t.Fatal("write-back cleaned a frame changed after its copy")
	}
	if r, ok := ft.RecLSN(0); !ok || r != 100 || r > 250 {
		t.Fatalf("recLSN = %d, %v; want 100 (<= the re-dirty's 250)", r, ok)
	}
	// An X section that changed nothing still invalidates the clean: a
	// conservative extra write-back, never a lost change.
	v = ft.VersionOf(0)
	ft.ExclusiveTryAcquire(0)
	if ft.CleanIfUnchanged(0, v) {
		t.Fatal("clean succeeded while X is held")
	}
	ft.ExclusiveRelease(0)
}

// TestMinRecLSNProperty: MinRecLSN is the minimum of the recLSNs of the frames
// marked dirty (first mark wins) and not cleaned.
func TestMinRecLSNProperty(t *testing.T) {
	type op struct {
		Frame uint8
		LSN   uint32
		Clean bool
	}
	_, ft := smallTable(t, 16)
	prop := func(ops []op) bool {
		for f := range uint32(16) {
			ft.CleanIfUnchanged(f, ft.VersionOf(f))
		}
		model := map[uint32]uint64{}
		for _, o := range ops {
			f := uint32(o.Frame % 16)
			if o.Clean {
				ft.CleanIfUnchanged(f, ft.VersionOf(f))
				delete(model, f)
				continue
			}
			ft.MarkDirty(f, uint64(o.LSN))
			if _, ok := model[f]; !ok {
				model[f] = uint64(o.LSN)
			}
		}
		m, ok := ft.MinRecLSN()
		if ok != (len(model) > 0) {
			return false
		}
		for _, r := range model {
			if r < m {
				return false
			}
		}
		if ok {
			found := false
			for _, r := range model {
				found = found || r == m
			}
			return found
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 300}); err != nil {
		t.Fatal(err)
	}
}
