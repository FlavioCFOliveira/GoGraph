package paged

import (
	"errors"
	"io"
	"os"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// WALFS is the filesystem a paged store's write-ahead log is written and read
// through when [Options.WALFS] is set: the method set of the WAL writer's
// backend (wal.OpenFSWithOptions). The control-file probe and the recovery
// scan read the log through the same value, opening files with os.O_RDONLY.
//
// It exists for in-memory test disks (internal/testfw/simdisk), which run the
// whole paged store over a simulated disk; production stores leave
// [Options.WALFS] nil and use the operating-system filesystem. A WAL opened
// through a WALFS takes no OS lock (wal.OpenFSWithOptions), so the caller
// guarantees a single open store per directory.
//
// A WALFS that also implements wal.IdentityFS lets an open tell a store from a copy of
// it; without that, every open reads every page of the store ([Options.AssertNotCopied]).
//
// Implementations must be safe for concurrent use: the WAL writer, the
// recovery scan and the checkpoint's segment removal may call it from
// different goroutines.
type WALFS interface {
	// OpenFile opens (or creates, per flag) the file at path. With
	// os.O_EXCL it fails with an error satisfying errors.Is(err,
	// os.ErrExist) when the file exists; a missing file yields an error
	// satisfying errors.Is(err, os.ErrNotExist). A file opened without
	// os.O_APPEND writes at its position ([wal.WALFile]).
	OpenFile(path string, flag int) (wal.WALFile, error)
	// Rename atomically moves oldPath onto newPath.
	Rename(oldPath, newPath string) error
	// Remove deletes path.
	Remove(path string) error
	// ParentDirSync fsyncs the parent directory of childPath.
	ParentDirSync(childPath string) error
	// ReadDir lists the entry names of dir; an error satisfying
	// errors.Is(err, os.ErrNotExist) when it is absent.
	ReadDir(dir string) ([]string, error)
	// MkdirAll creates dir and any missing parent.
	MkdirAll(dir string) error
}

// walLogFS is the read-only log view (wal.LogFS) of a [WALFS]: the control
// file probe and the recovery scan read through it.
type walLogFS struct{ fsys WALFS }

// Open opens path read-only.
func (l walLogFS) Open(path string) (io.ReadCloser, error) {
	return l.fsys.OpenFile(path, os.O_RDONLY)
}

// Identity implements wal.IdentityFS over a WALFS that does.
func (l walLogFS) Identity(path string) (wal.FileIdentity, uint64, error) {
	if ids, ok := l.fsys.(wal.IdentityFS); ok {
		return ids.Identity(path)
	}
	return wal.FileIdentity{}, 0, errors.ErrUnsupported
}

// SetModTime implements wal.IdentityFS; a log view changes nothing.
func (walLogFS) SetModTime(string, time.Time) error { return errors.ErrUnsupported }

// osControlFS reads the identity of a control file of the operating system.
type osControlFS struct {
	wal.LogFS // nil: only the identity is asked for
	wal.OSIdentity
}

// ReadDir lists the entry names of dir.
func (l walLogFS) ReadDir(dir string) ([]string, error) { return l.fsys.ReadDir(dir) }
