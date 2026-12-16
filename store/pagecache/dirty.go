package pagecache

import "iter"

// Dirty page table (sprint 382 task 3401; 3390 C7; docs/storage-format-v1.md
// §15.1, §15.3, §16). The table is the DIRTY bit of each frame's state word plus
// the per-frame recLSN array, valid iff DIRTY. It has no lock: dirtying and
// cleaning are CAS transitions of the state word, and the minimum is computed
// by a scan of atomics.

// MarkDirty marks frame f dirty. The caller holds f's exclusive latch and is
// about to log a change to the page. If the frame was clean, recLSN becomes its
// recLSN and MarkDirty returns true; if it was already dirty, its recLSN is kept
// and MarkDirty returns false.
//
// recLSN must be the WAL insert position read inside the X section BEFORE the
// change's record is reserved (§15.1), never the record's end: redo starting at
// [FrameTable.MinRecLSN] must not skip the record that first dirtied the page.
// Because the dirty mark is published before the reservation, a checkpoint that
// reads its redo point P0 under the reservation and then scans sees every frame
// holding a record below P0.
//
// recLSN is stored before DIRTY is set, so a scan that sees DIRTY sees a valid
// recLSN.
func (t *FrameTable) MarkDirty(f uint32, recLSN uint64) bool {
	w := &t.state[f]
	if w.Load()&bitDirty != 0 {
		return false
	}
	t.recLSN[f].Store(recLSN)
	for {
		s := w.Load()
		if s&bitDirty != 0 {
			// Only an X holder dirties a frame, so under the contract no other
			// goroutine can have set the bit since the first load.
			return false
		}
		if w.CompareAndSwap(s, s|bitDirty) {
			return true
		}
	}
}

// CleanIfUnchanged clears frame f's DIRTY bit after a successful write-back and
// reports whether it did. v is the frame version the write-back copied under
// the shared latch (from [FrameTable.State] while holding S, see
// [FrameTable.VersionOf]). The bit is cleared only if no exclusive latch was
// taken since (version and X unchanged), so a frame re-dirtied while its
// write-back was in flight stays dirty with its earlier recLSN, which is no
// later than its new first change (3390 C7, the lost-dirty race of FINDING
// 4220).
func (t *FrameTable) CleanIfUnchanged(f uint32, v Version) bool {
	w := &t.state[f]
	for {
		s := w.Load()
		if s&bitDirty == 0 {
			return true
		}
		if s&validateMask != uint64(v) {
			return false
		}
		if w.CompareAndSwap(s, s&^bitDirty) {
			return true
		}
	}
}

// VersionOf returns the version and X bits of frame f's current state word, the
// value [FrameTable.CleanIfUnchanged] compares. A write-back reads it while it
// holds the frame's shared latch, before or after its copy.
func (t *FrameTable) VersionOf(f uint32) Version {
	return Version(t.state[f].Load() & validateMask)
}

// RecLSN returns frame f's recLSN and true if the frame is dirty.
func (t *FrameTable) RecLSN(f uint32) (uint64, bool) {
	if t.state[f].Load()&bitDirty == 0 {
		return 0, false
	}
	return t.recLSN[f].Load(), true
}

// MinRecLSN returns the smallest recLSN over the frames dirty during the scan,
// and false when none was. It takes no lock and allocates nothing: one pass of
// atomic loads over the frame metadata (two words per frame).
//
// A frame cleaned and re-dirtied during the scan may be seen with its new
// recLSN; its earlier changes were written back by then, so the result still
// bounds every change not on disk. A frame dirtied after the caller read its
// redo point P0 has recLSN >= P0 (§15.3), so the checkpoint's
// min(P0, MinRecLSN) is exact.
func (t *FrameTable) MinRecLSN() (uint64, bool) {
	var (
		lowest uint64
		found  bool
	)
	for i := range t.state {
		if t.state[i].Load()&bitDirty == 0 {
			continue
		}
		r := t.recLSN[i].Load()
		if !found || r < lowest {
			lowest, found = r, true
		}
	}
	return lowest, found
}

// DirtyFrames yields every frame dirty when the scan reaches it, with its
// recLSN, in frame order. The fuzzy checkpoint and the background writer
// consume it; the binding of a yielded frame is read with [FrameTable.Binding]
// under the latch the consumer takes for the write-back.
func (t *FrameTable) DirtyFrames() iter.Seq2[uint32, uint64] {
	return func(yield func(uint32, uint64) bool) {
		for i := range t.state {
			if t.state[i].Load()&bitDirty == 0 {
				continue
			}
			if !yield(uint32(i), t.recLSN[i].Load()) {
				return
			}
		}
	}
}
