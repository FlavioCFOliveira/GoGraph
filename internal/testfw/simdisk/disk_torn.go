package simdisk

import (
	"bytes"
	"fmt"
	"io/fs"
	"slices"
)

// SectorRun names Sectors consecutive sectors of the file at Path, starting at
// byte offset Off. Off is a multiple of the 512-byte sector size and Sectors
// is positive. It is the unit [Disk.CrashHostTorn] tears.
type SectorRun struct {
	Path    string
	Off     int64
	Sectors int
}

// CrashHostTorn is [Disk.CrashHost] in which the write-back of some
// unsynced in-place overwrites was in flight when the power went: the live
// bytes of every run — what the process last wrote there, synced or not —
// reach stable storage, and every other unsynced byte is lost as CrashHost
// loses it.
//
// # Why CrashHost alone cannot produce a torn page
//
// [Disk.CrashHost] reverts each file to its durable image, so an in-place
// overwrite that was never fsynced is lost WHOLE: [simFile.preserveDurableBelow]
// pins the old bytes before the write, and the revert restores all of them.
// [Disk.ArmTornAppendAt] tears only a growing write. Neither leaves the
// state a database page store must repair — a page rewritten in place whose
// first sectors carry the new image and whose remaining sectors the old one —
// because a device guarantees atomicity per sector, not per 16 KiB page, and a
// volatile write cache persists the sectors of an unflushed write in no
// particular order (PostgreSQL full_page_writes; InnoDB doublewrite buffer).
// A run of the first K sectors of a page write is that state.
//
// # Legality
//
// Keeping written-but-unsynced bytes never grants durability a real crash
// could not: every byte kept is one the process handed to write(2), and the
// sector is the device's atomic unit. Runs are restricted to bytes inside both
// the live file and the durable image (an in-place overwrite); a growing
// write's partial persistence is [Disk.ArmTornAppendAt]'s.
//
// Every run is validated before anything changes: on an error the disk is
// untouched and no crash happens. [Disk.LastCrashTornSectors] reports how
// many kept sectors actually differed from the durable image, the
// non-vacuity observable of a torn-page scenario. It draws nothing from the
// seed.
func (d *Disk) CrashHostTorn(runs ...SectorRun) error {
	d.incarnation.Lock()
	defer d.incarnation.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range runs {
		if err := d.checkSectorRunLocked(r); err != nil {
			return err
		}
	}
	var torn int64
	for _, r := range runs {
		f := d.files[r.Path]
		end := r.Off + int64(r.Sectors)*sectorSize
		f.preserveDurableBelow(r.Off)
		for off := r.Off; off < end; off += sectorSize {
			dst := f.durableData[off : off+sectorSize]
			src := f.data[off : off+sectorSize]
			if !bytes.Equal(dst, src) {
				copy(dst, src)
				torn++
			}
		}
	}
	d.crashHostLocked()
	d.lastCrashTornSectors = torn
	return nil
}

// checkSectorRunLocked reports why r cannot be torn, or nil. The caller holds
// d.mu.
func (d *Disk) checkSectorRunLocked(r SectorRun) error {
	f, ok := d.files[r.Path]
	if !ok {
		return &fs.PathError{Op: "crash-torn", Path: r.Path, Err: fs.ErrNotExist}
	}
	if r.Off < 0 || r.Off%sectorSize != 0 || r.Sectors <= 0 {
		return fmt.Errorf("simdisk: CrashHostTorn %s: run off=%d sectors=%d is not sector-aligned and non-empty", r.Path, r.Off, r.Sectors)
	}
	end := r.Off + int64(r.Sectors)*sectorSize
	if end > int64(len(f.data)) || end > f.durableSize() {
		return fmt.Errorf("simdisk: CrashHostTorn %s: run [%d, %d) is not inside both the live file (%d bytes) and its durable image (%d bytes)",
			r.Path, r.Off, end, len(f.data), f.durableSize())
	}
	return nil
}

// LastCrashTornSectors reports how many sectors the most recent crash kept
// from written-but-unsynced bytes that differed from the durable image
// ([Disk.CrashHostTorn]); zero after any other crash.
func (d *Disk) LastCrashTornSectors() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastCrashTornSectors
}

// CrashHostSectors is [Disk.CrashHost] in which the write-back of every unsynced change
// was in flight when the power went, growing files included: each sector of a file that
// differs from its durable image reaches stable storage when keep says so, and each file
// whose size differs has its new size when resized says so, else its old one. A sector
// that did not get there holds what it held before, and zeros where the file grew.
//
// It is the state that assumptions A2 to A4 of the storage format allow: a sector is
// written whole or not at all, in any order, and a sector never written since the file
// was extended reads as zeros. A sector written twice since the last fsync has its first
// or its last content here, never one in between.
//
// A page lost to a failed fsync takes part: a write that failed may have reached the disk in
// part.
//
// keep and resized run under the disk's lock and must not call it. Names follow the rules
// of [Disk.CrashHost]. [Disk.LastCrashTornSectors] counts the sectors kept.
func (d *Disk) CrashHostSectors(keep func(path string, sector int64) bool, resized func(path string) bool) {
	d.incarnation.Lock()
	defer d.incarnation.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	paths := make([]string, 0, len(d.files))
	for p := range d.files {
		paths = append(paths, p)
	}
	slices.Sort(paths) // keep may draw from a seed
	var torn int64
	for _, p := range paths {
		f := d.files[p]
		old := f.durableImage()
		if bytes.Equal(old, f.data) {
			continue
		}
		size := len(old)
		if len(f.data) != len(old) && resized(p) {
			size = len(f.data)
		}
		img := make([]byte, size)
		copy(img, old)
		for off := 0; off < size; off += sectorSize {
			end := min(off+sectorSize, size, len(f.data))
			if off < end && !bytes.Equal(img[off:end], f.data[off:end]) && keep(p, int64(off/sectorSize)) {
				copy(img[off:end], f.data[off:end])
				torn++
			}
		}
		f.durableData, f.durableLen = img, 0
		f.truncPending, f.tornTailSet = false, false
	}
	d.crashHostLocked()
	d.lastCrashTornSectors = torn
}
