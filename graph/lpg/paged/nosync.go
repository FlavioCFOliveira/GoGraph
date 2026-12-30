package paged

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The in-memory mode (D3a) runs the paged engine over a private temporary
// directory with no fsync: the data files and the WAL are the same code path
// as a durable store, but nothing is ever forced to the device, because the
// directory is deleted at Close and nothing in it must survive a crash. The
// two filesystems below are the only difference: every Sync and directory
// sync is a no-op. A commit does not even write the log ([Tx.logDurable]): the log goes to its file
// when its buffer is full, when a page is written back, and at a checkpoint. They are used only for a directory created by
// os.MkdirTemp (mode 0700, owned by this process), so no other user can
// plant a link inside it.

// noSyncDataFS is the data-file filesystem of the in-memory mode: the
// operating-system filesystem with every file and directory sync elided.
// It is safe for concurrent use, as its inner filesystem is.
type noSyncDataFS struct {
	inner *pagefile.OSFS
}

// OpenFile implements pagefile.FS.
func (f noSyncDataFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.inner.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return noSyncDataFile{file}, nil
}

// Remove implements pagefile.FS.
func (f noSyncDataFS) Remove(path string) error { return f.inner.Remove(path) }

// Rename implements pagefile.FS.
func (f noSyncDataFS) Rename(oldPath, newPath string) error { return f.inner.Rename(oldPath, newPath) }

// SyncDir implements pagefile.FS; it does nothing (in-memory mode).
func (noSyncDataFS) SyncDir(string) error { return nil }

// MkdirAll implements pagefile.FS.
func (f noSyncDataFS) MkdirAll(dir string) error { return f.inner.MkdirAll(dir) }

// noSyncDataFile is a data file whose Sync does nothing.
type noSyncDataFile struct {
	pagefile.File
}

// Sync implements pagefile.File; it does nothing (in-memory mode).
func (noSyncDataFile) Sync() error { return nil }

// noSyncWALFS is the WAL filesystem of the in-memory mode: the
// operating-system filesystem with every file and directory sync elided. It
// satisfies the WAL writer's filesystem seam (wal.OpenFSWithOptions). It is
// safe for concurrent use.
type noSyncWALFS struct {
	wal.OSIdentity
	// drop, when not nil and set, makes every write to a log file do nothing: the store is
	// closing and its directory goes with it ([Components.Close], rmp #4176).
	drop *atomic.Bool
}

// OpenFile opens path with flag at mode 0600.
func (f noSyncWALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	file, err := os.OpenFile(filepath.Clean(path), flag, 0o600)
	if err != nil {
		return nil, err
	}
	return noSyncWALFile{File: file, drop: f.drop}, nil
}

// Rename atomically moves oldPath onto newPath.
func (noSyncWALFS) Rename(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }

// Remove deletes path.
func (noSyncWALFS) Remove(path string) error { return os.Remove(path) }

// ParentDirSync does nothing (in-memory mode).
func (noSyncWALFS) ParentDirSync(string) error { return nil }

// ReadDir lists the entry names of dir.
func (noSyncWALFS) ReadDir(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(ents))
	for i, e := range ents {
		names[i] = e.Name()
	}
	return names, nil
}

// MkdirAll creates dir and any missing parent with owner-only access.
func (noSyncWALFS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

// noSyncWALFile is a WAL file whose Sync does nothing.
type noSyncWALFile struct {
	*os.File
	drop *atomic.Bool // of the filesystem
}

// Write implements wal.WALFile.
func (f noSyncWALFile) Write(b []byte) (int, error) {
	if f.drop != nil && f.drop.Load() {
		return len(b), nil
	}
	return f.File.Write(b)
}

// Sync implements wal.WALFile; it does nothing (in-memory mode).
func (noSyncWALFile) Sync() error { return nil }

// Preallocate implements wal.Preallocator.
func (f noSyncWALFile) Preallocate(off, n int64) error { return wal.PreallocateFile(f.File, off, n) }

// removeTempDir deletes the in-memory mode's temporary directory. A directory
// already gone is not an error.
func removeTempDir(dir string) error {
	if dir == "" {
		return nil
	}
	// The lock file goes last: when the process is killed here, the next in-memory store
	// finishes the removal (memdir.go).
	entries, _ := os.ReadDir(dir) // an error shows again in the removal below
	for _, e := range entries {
		if e.Name() != memLockName {
			_ = os.RemoveAll(filepath.Join(dir, e.Name())) // as above
		}
	}
	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
