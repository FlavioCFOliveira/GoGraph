package sim

import (
	"bytes"
	"fmt"
	"io/fs"
)

// SectorRun names Sectors consecutive sectors of the file at Path, starting at
// byte offset Off. Off is a multiple of the 512-byte sector size and Sectors
// is positive. It is the unit [SimDisk.CrashHostTorn] tears.
type SectorRun struct {
	Path    string
	Off     int64
	Sectors int
}

// CrashHostTorn is [SimDisk.CrashHost] in which the write-back of some
// unsynced in-place overwrites was in flight when the power went: the live
// bytes of every run — what the process last wrote there, synced or not —
// reach stable storage, and every other unsynced byte is lost as CrashHost
// loses it.
//
// # Why CrashHost alone cannot produce a torn page
//
// [SimDisk.CrashHost] reverts each file to its durable image, so an in-place
// overwrite that was never fsynced is lost WHOLE: [simFile.preserveDurableBelow]
// pins the old bytes before the write, and the revert restores all of them.
// [SimDisk.ArmTornAppendAt] tears only a growing write. Neither leaves the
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
// write's partial persistence is [SimDisk.ArmTornAppendAt]'s.
//
// Every run is validated before anything changes: on an error the disk is
// untouched and no crash happens. [SimDisk.LastCrashTornSectors] reports how
// many kept sectors actually differed from the durable image, the
// non-vacuity observable of a torn-page scenario. It draws nothing from the
// [Seed]. It is driven from the single simulation goroutine, like CrashHost.
func (d *SimDisk) CrashHostTorn(runs ...SectorRun) error {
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
func (d *SimDisk) checkSectorRunLocked(r SectorRun) error {
	f, ok := d.files[r.Path]
	if !ok {
		return &fs.PathError{Op: "crash-torn", Path: r.Path, Err: fs.ErrNotExist}
	}
	if r.Off < 0 || r.Off%sectorSize != 0 || r.Sectors <= 0 {
		return fmt.Errorf("sim: CrashHostTorn %s: run off=%d sectors=%d is not sector-aligned and non-empty", r.Path, r.Off, r.Sectors)
	}
	end := r.Off + int64(r.Sectors)*sectorSize
	if end > int64(len(f.data)) || end > f.durableSize() {
		return fmt.Errorf("sim: CrashHostTorn %s: run [%d, %d) is not inside both the live file (%d bytes) and its durable image (%d bytes)",
			r.Path, r.Off, end, len(f.data), f.durableSize())
	}
	return nil
}

// LastCrashTornSectors reports how many sectors the most recent crash kept
// from written-but-unsynced bytes that differed from the durable image
// ([SimDisk.CrashHostTorn]); zero after any other crash.
func (d *SimDisk) LastCrashTornSectors() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastCrashTornSectors
}
