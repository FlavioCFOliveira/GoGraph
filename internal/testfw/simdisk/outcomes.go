package simdisk

import (
	"bytes"
	"maps"
	"slices"
	"strings"
)

// outcomes.go: what a power failure may leave beyond losing all that was not synced (rmp #4092).

// Outcome is something that a power failure may leave, and that a program must bear.
type Outcome uint8

const (
	// OutcomeNamesSurvive means that a new name that was not synced may be there, with what its content had
	// durable, often nothing. Without it such a name is lost.
	OutcomeNamesSurvive Outcome = iota
	// OutcomeDirsUnordered means that of the unsynced changes of names in different directories any may be
	// there. Without it those that are there are the first ones, and an fsync of a directory
	// makes all changes before it durable, those in other directories too.
	OutcomeDirsUnordered
	// OutcomeInnerNames means that a renamed directory may be there without the unsynced changes of names
	// inside it, also after the fsync of its own name. Without it they are durable with it.
	OutcomeInnerNames
	// OutcomeOldNameReturns means that after a failed fsync has lost a rename ([Disk.SetDirSyncFaultLoses])
	// and its new name was changed again and synced, the old name may still be on the disk.
	// Without it the old name is gone then.
	OutcomeOldNameReturns
	// OutcomeHalfRename means that a failed fsync of the directory that a file or a directory was renamed
	// out of ([Disk.SetDirSyncFaultLoses]) may lose the removal of the old name: it is on the
	// disk beside the new one, and no later fsync removes it. Without it the rename stays whole.
	OutcomeHalfRename
	// OutcomeOlderSector means that a sector that was written several times since the last fsync, and that
	// [Disk.CrashHostSectors] or an fsync in flight keeps, may hold any of these contents. Without
	// it that is the last one.
	OutcomeOlderSector
	// OutcomePartialSync means that an fsync in flight at [Disk.CrashHost] may have written any of the
	// sectors of its file, and the new size or not. Without it it has written nothing.
	OutcomePartialSync
	// OutcomeStaleBlocks means that where a file grew and a write did not reach the disk, the block may hold
	// what a removed file had there, instead of zeros. It breaks assumption A3 of the storage format
	// (§14.8), so it is off on a new disk: with it an open may be refused, and still no
	// acknowledged commit may be dropped.
	OutcomeStaleBlocks
	// OutcomeSegmentSize means that a log segment (*.wal) that grew, and whose new size a crash keeps,
	// may have any size in whole blocks between the old and the new one instead. Without it a
	// file has its old size or the new one.
	OutcomeSegmentSize
	// OutcomeSegmentNames means that of the unsynced changes of names of log segments (*.wal) in one
	// directory any may be there; only those of the same name keep their order. Without it those
	// that are there are the first ones, as in a directory of one block.
	OutcomeSegmentNames

	outcomeCount
)

const (
	// outcomeSeedMix separates the streams of the outcomes from each other and from the others.
	outcomeSeedMix = 0x9e3779b97f4a7c15
	// maxOlder bounds how many contents of a sector are kept beside the last one. A sample of
	// all is kept, so each of them can come up.
	maxOlder = 3
	// blockSize is the unit in which a file system gives space to files.
	blockSize = 4096
	// maxFreed bounds the blocks of removed files that are kept, also as a sample.
	maxFreed = 256
)

// outcomeSet is the state of the outcomes of one disk. Each has a stream of its own, so that
// one does not move the draws of another.
type outcomeSet struct {
	off    [outcomeCount]bool
	seed   [outcomeCount]*source
	hits   [outcomeCount]int64
	nFreed int
}

func newOutcomes(seed uint64) (s outcomeSet) {
	for i := range s.seed {
		s.seed[i] = newSource(seed ^ outcomeSeedMix*uint64(i+1))
	}
	s.off[OutcomeStaleBlocks] = true
	return s
}

// SetOutcome allows or forbids an outcome; the seed draws whether one that is allowed happens. On
// a new disk all are allowed but [OutcomeStaleBlocks]. Call it before the disk is used.
func (d *Disk) SetOutcome(o Outcome, allowed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.outcomes.off[o] = !allowed
}

// ForbidOutcomes forbids every outcome, for a test that states what exactly a crash leaves.
func (d *Disk) ForbidOutcomes() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for o := range d.outcomes.off {
		d.outcomes.off[o] = true
	}
}

// OutcomeCount returns how often an outcome has happened on this disk.
func (d *Disk) OutcomeCount(o Outcome) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.outcomes.hits[o]
}

// isSegment reports whether path names a log segment. Their directory can have many blocks, and
// they grow by many writes; data files grow by truncate, and their directory holds six names.
func isSegment(path string) bool { return strings.HasSuffix(path, ".wal") }

// happens draws whether o happens now. The caller holds d.mu.
func (d *Disk) happens(o Outcome) bool {
	if d.outcomes.off[o] || !d.outcomes.seed[o].Bool(0.5) {
		return false
	}
	d.outcomes.hits[o]++
	return true
}

// versions is a sample of what a sector held between two fsyncs, without the last content.
type versions struct {
	n    int // how many there were
	kept [][]byte
}

// keepOlderLocked keeps what the sectors of [from, to) hold before they are written again. The
// caller holds d.mu.
func (d *Disk) keepOlderLocked(f *simFile, from, to int64) {
	if d.outcomes.off[OutcomeOlderSector] || from >= to {
		return
	}
	for s := from / sectorSize; s <= (to-1)/sectorSize; s++ {
		if !f.isDirty(s) {
			continue
		}
		if f.older == nil {
			f.older = map[int64]*versions{}
		}
		v := f.older[s]
		if v == nil {
			v = &versions{}
			f.older[s] = v
		}
		v.n++
		at := len(v.kept)
		if at == maxOlder {
			if at = d.outcomes.seed[OutcomeOlderSector].IntN(v.n); at >= maxOlder {
				continue
			}
		} else {
			v.kept = append(v.kept, nil)
		}
		b := make([]byte, sectorSize)
		copy(b, f.data[s*sectorSize:])
		v.kept[at] = b
	}
}

func (f *simFile) isDirty(s int64) bool {
	return s/64 < int64(len(f.dirty)) && f.dirty[s/64]&(1<<(s%64)) != 0
}

// setDirty marks the sectors of [from, to) as written since the last fsync.
func (f *simFile) setDirty(from, to int64) {
	if from >= to {
		return
	}
	last := (to - 1) / sectorSize
	if n := int(last/64) + 1 - len(f.dirty); n > 0 {
		f.dirty = append(f.dirty, make([]uint64, n)...)
	}
	for s := from / sectorSize; s <= last; s++ {
		f.dirty[s/64] |= 1 << (s % 64)
	}
}

// clean forgets what was written to the sectors of [from, to). A sector cut by to stays, unless
// to is the end of the file.
func (f *simFile) clean(from, to int64) {
	end := to / sectorSize
	if to >= int64(len(f.data)) {
		end = int64(len(f.dirty)) * 64
	}
	if from == 0 && end >= int64(len(f.dirty))*64 {
		clear(f.dirty)
		f.older = nil
		return
	}
	for s := from / sectorSize; s < min(end, int64(len(f.dirty))*64); s++ {
		f.dirty[s/64] &^= 1 << (s % 64)
		delete(f.older, s)
	}
}

// SyncBegun tells the disk that a process dies in an fsync of the file at path, before the disk has
// seen the call: a host crash finds that fsync in flight ([OutcomePartialSync]).
func (d *Disk) SyncBegun(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.files[path]; ok {
		f.begun = true
	}
}

// tearInFlightLocked writes a part of every file whose fsync is in flight. The caller holds d.mu.
func (d *Disk) tearInFlightLocked() {
	if d.outcomes.off[OutcomePartialSync] {
		return
	}
	r := d.outcomes.seed[OutcomePartialSync]
	for _, p := range slices.Sorted(maps.Keys(d.files)) {
		f := d.files[p]
		if f.syncing == 0 && !f.begun || f.tornTailSet { // that arm says what is left
			continue
		}
		share := r.IntN(5) // of the sectors, in quarters
		size := f.durableSize()
		torn := d.tearLocked(p, f, func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(2) == 0 })
		if torn > 0 || size != f.durableSize() {
			d.outcomes.hits[OutcomePartialSync]++
		}
	}
}

// tearLocked makes a part of what the file has unsynced durable, as [Disk.CrashHostSectors] says, and
// returns the number of sectors. The caller holds d.mu.
func (d *Disk) tearLocked(p string, f *simFile, keep func(string, int64) bool, resized func(string) bool) (torn int64) {
	old := f.durableImage()
	if bytes.Equal(old, f.data) && len(f.older) == 0 {
		return 0
	}
	size := len(old)
	if len(f.data) != len(old) && resized(p) {
		size = len(f.data)
		// The ends of blocks between the two sizes.
		if n := (size-1)/blockSize - len(old)/blockSize; n > 0 && isSegment(p) && d.happens(OutcomeSegmentSize) {
			size = (len(old)/blockSize + 1 + d.outcomes.seed[OutcomeSegmentSize].IntN(n)) * blockSize
		}
	}
	img := make([]byte, size)
	copy(img, old)
	var stale []byte // for the rest of the block
	for off := 0; off < size; off += sectorSize {
		s := int64(off / sectorSize)
		if off%blockSize == 0 {
			stale = nil
			if off >= len(old) && !d.outcomes.off[OutcomeStaleBlocks] && f.dirtyBlock(s) {
				stale = d.staleBlockLocked()
			}
		}
		end := min(off+sectorSize, size, len(f.data))
		if off >= end {
			continue
		}
		v := f.older[s]
		switch {
		case (v != nil || !bytes.Equal(img[off:end], f.data[off:end])) && keep(p, s):
			src := f.data[off:end]
			if v != nil && !d.outcomes.off[OutcomeOlderSector] {
				if i := d.outcomes.seed[OutcomeOlderSector].IntN(len(v.kept) + 1); i < len(v.kept) {
					if o := v.kept[i][:end-off]; !bytes.Equal(o, src) && !bytes.Equal(o, img[off:end]) {
						d.outcomes.hits[OutcomeOlderSector]++
						src = o
					}
				}
			}
			if !bytes.Equal(img[off:end], src) {
				torn++
			}
			copy(img[off:end], src)
		case stale != nil:
			copy(img[off:end], stale[off%blockSize:])
		}
	}
	f.durableData, f.durableLen = img, 0
	f.truncPending, f.tornTailSet = false, false
	return torn
}

// dirtyBlock reports whether a sector of the block that starts at sector s was written.
func (f *simFile) dirtyBlock(s int64) bool {
	for i := range int64(blockSize / sectorSize) {
		if f.isDirty(s + i) {
			return true
		}
	}
	return false
}

// staleBlockLocked draws the block of a removed file, or nil. The caller holds d.mu.
func (d *Disk) staleBlockLocked() []byte {
	if len(d.freed) == 0 || !d.happens(OutcomeStaleBlocks) {
		return nil
	}
	return d.freed[d.outcomes.seed[OutcomeStaleBlocks].IntN(len(d.freed))]
}

// freeLocked takes the blocks of files that were removed. The caller holds d.mu.
func (d *Disk) freeLocked(files map[string]*simFile) {
	if d.outcomes.off[OutcomeStaleBlocks] {
		return
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		data := files[p].data
		for off := 0; off < len(data); off += blockSize {
			b := make([]byte, blockSize)
			copy(b, data[off:])
			if bytes.Count(b, []byte{0}) == blockSize {
				continue
			}
			d.outcomes.nFreed++
			if len(d.freed) < maxFreed {
				d.freed = append(d.freed, b)
			} else if i := d.outcomes.seed[OutcomeStaleBlocks].IntN(d.outcomes.nFreed); i < maxFreed {
				d.freed[i] = b
			}
		}
	}
}

// freeLostLocked is [Disk.freeLocked] for the files that a power failure left without a name.
func (d *Disk) freeLostLocked(before map[string]*simFile) {
	if d.outcomes.off[OutcomeStaleBlocks] {
		return
	}
	there := map[*simFile]bool{}
	for _, f := range d.files {
		there[f] = true
	}
	maps.DeleteFunc(before, func(_ string, f *simFile) bool { return there[f] })
	d.freeLocked(before)
}
