package simdisk

import (
	"io/fs"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// A file of the disk has an identity, as one of a real file system has: a number and a
// birth time that a rename keeps, and a modification time that every write moves. The
// clock behind it counts operations, so runs stay reproducible.

// tickLocked advances the clock of the disk. The caller holds d.mu.
func (d *Disk) tickLocked() time.Time {
	d.ticks++
	return time.Unix(int64(d.ticks), 0) //nolint:gosec // G115: a count of operations
}

// newFileLocked returns a new file for path. The caller holds d.mu.
func (d *Disk) newFileLocked(path string) *simFile {
	t := d.tickLocked()
	return &simFile{faulted: make(map[int]bool), direntDurable: isRootLevel(path), ino: d.ticks, birth: d.ticks, mod: t, durableMod: t}
}

func (d *Disk) identity(path string) (wal.FileIdentity, uint64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return wal.FileIdentity{}, 0, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	}
	return wal.FileIdentity{
		Inode: f.ino, BirthSec: int64(f.birth), //nolint:gosec // G115: a count of operations
		ModSec: f.mod.Unix(), ModNsec: uint32(f.mod.Nanosecond()), //nolint:gosec // G115: below 1e9
		Valid: true,
	}, 1, nil
}

// SetModTime sets the modification time of the file at path; the next fsync of the file
// makes it durable.
func (d *Disk) SetModTime(path string, t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return &fs.PathError{Op: "chtimes", Path: path, Err: fs.ErrNotExist}
	}
	f.mod = t
	return nil
}

var (
	_ wal.IdentityFS = WALFS{}
	_ wal.IdentityFS = LogFS{}
)

// Identity implements [wal.IdentityFS].
func (s WALFS) Identity(path string) (id wal.FileIdentity, links uint64, err error) {
	err = s.disk.inIncarnation(s.gen, func() (err error) {
		id, links, err = s.disk.identity(path)
		return err
	})
	return id, links, err
}

// SetModTime implements [wal.IdentityFS].
func (s WALFS) SetModTime(path string, t time.Time) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.SetModTime(path, t) })
}

// Identity implements [wal.IdentityFS].
func (s LogFS) Identity(path string) (wal.FileIdentity, uint64, error) {
	return WALFS(s).Identity(path)
}

// SetModTime implements [wal.IdentityFS].
func (s LogFS) SetModTime(path string, t time.Time) error { return WALFS(s).SetModTime(path, t) }
