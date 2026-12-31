package wal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/internal/nolog"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
)

// WALFile is the minimal open-handle interface that [Writer] requires of its
// underlying file. *os.File and *testfs.FaultFile both satisfy it, which lets
// fault-injection tests substitute a synthetic file without touching
// production paths.
//
// It is exported so an external filesystem backend (such as
// internal/testfw/simdisk) can name it as the return type of its
// [walFS].OpenFile method and thereby satisfy the unexported walFS interface,
// exactly as [github.com/FlavioCFOliveira/GoGraph/store/snapshot.File] is
// exported for the snapshot seam. Production callers open WAL files via [Open]
// and never reference this type directly; tests reach for
// [OpenWith] / [OpenFS].
//
// A file that was opened without os.O_APPEND reads and writes at its position, which every Read, Write and
// Seek moves, as an *os.File does. The segments of a [PagedVersion] log are opened so: the writer
// seeks back and writes over zeros. A file that appended there would put frames behind the zeros.
//
// Concurrency: a WALFile is used by a single [Writer] whose own mutex
// serialises every access; any implementation's further guarantees are its own.
type WALFile interface {
	io.Writer
	// Reader lets the writer scan the files it reopens (the legacy log it
	// seals, the tail segment whose torn tail it discards).
	io.Reader
	io.Seeker
	// Sync flushes OS write buffers to durable storage.
	Sync() error
	// Truncate resizes the file to size bytes.
	Truncate(size int64) error
	// Close releases underlying OS resources.
	Close() error
}

// Preallocator is implemented by a [WALFile] that can allocate disk space ahead of a
// write. Preallocate allocates the n bytes from offset off on without changing the size
// or the content of the file, and fails with an error that wraps syscall.ENOSPC when the
// disk is full. An *os.File needs no implementation; a wrapper of one has to pass the
// call on with [PreallocateFile]. The writer calls it from one goroutine at a time, so an
// implementation need not be safe for concurrent use.
type Preallocator interface {
	Preallocate(off, n int64) error
}

// PreallocateFile allocates disk space in f as [Preallocator] states, where the system
// can do it without changing the size of the file (Linux, macOS), and returns an error
// that wraps errors.ErrUnsupported elsewhere. Safe for concurrent use as long as nobody changes the
// size of f meanwhile.
func PreallocateFile(f *os.File, off, n int64) error { return osPreallocate(f, off, n) }

// preallocate allocates disk space in f when f can.
func preallocate(f WALFile, off, n int64) error {
	switch f := f.(type) {
	case Preallocator:
		return f.Preallocate(off, n)
	case *os.File:
		return PreallocateFile(f, off, n)
	}
	return errors.ErrUnsupported
}

// walFS is the path-based filesystem surface a segmented [Writer] works
// through: opening files by path (with os.O_EXCL for a new segment), renaming
// and removing them, listing and creating the segment directory, and fsyncing
// a parent directory.
//
// The interface is intentionally unexported, mirroring the snapshot/recovery
// seams: production callers use [Open] (which installs [osWALFS]), while a test
// supplies an in-memory backend (internal/testfw/simdisk) via [OpenFS], so every
// segment creation, control-file write and segment unlink runs against the
// simulated disk and can be crashed.
type walFS interface {
	// OpenFile opens (or creates, per flag) the file at path. With os.O_EXCL
	// it fails with an error satisfying errors.Is(err, os.ErrExist) when the
	// file exists; a missing file yields os.ErrNotExist.
	OpenFile(path string, flag int) (WALFile, error)
	// Rename atomically moves oldPath onto newPath.
	Rename(oldPath, newPath string) error
	// Remove deletes path.
	Remove(path string) error
	// ParentDirSync fsyncs the parent directory of childPath.
	ParentDirSync(childPath string) error
	// ReadDir lists the entry names of dir; os.ErrNotExist when it is absent.
	ReadDir(dir string) ([]string, error)
	// MkdirAll creates dir and any missing parent.
	MkdirAll(dir string) error
}

// logDropper is implemented by a filesystem whose log nobody will ever read: that of an in-memory
// graph (graph/lpg/paged), which deletes its directory at Close. A [PagedVersion] writer over it
// hands out positions and keeps no record ([pagedLog.drop]).
type logDropper interface {
	// DropsLog reports whether the writer keeps no record. The type of its result is internal,
	// so no filesystem of a caller of the module has this method by accident.
	DropsLog() nolog.Answer
}

// osWALFS is the production WAL filesystem backend over the os package.
type osWALFS struct{ OSIdentity }

var _ walFS = osWALFS{}

// OpenFile opens path with the os flags the caller passes, at mode 0o600, so a
// WAL file is never world-readable.
func (osWALFS) OpenFile(path string, flag int) (WALFile, error) {
	f, err := storefile.OpenFile(path, flag)
	if err != nil {
		return nil, err // not f: a nil *os.File is no nil WALFile
	}
	return f, nil
}

func (osWALFS) Rename(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }

func (osWALFS) Remove(path string) error { return os.Remove(path) }

func (osWALFS) ParentDirSync(childPath string) error { return parentDirFsync(childPath) }

func (osWALFS) ReadDir(dir string) ([]string, error) { return readDirNames(dir) }

// MkdirAll creates dir with mode 0o700: the segments carry the graph mutation
// stream.
func (osWALFS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

// OpenFS opens or creates the segmented write-ahead log at walPath over a
// caller-supplied filesystem backend; see [OpenFSWithOptions].
func OpenFS(fsys walFS, walPath string) (*Writer, error) {
	return OpenFSWithOptions(fsys, walPath, Options{})
}

// OpenFSWithOptions is [OpenWithOptions] over a caller-supplied filesystem
// backend. It is the seam in-memory test backends (internal/testfw/simdisk)
// use to run the WAL against a simulated disk; production code uses [Open].
//
// It differs from [OpenWithOptions] in two ways. It takes no OS lock (flock has
// no analogue on an injected backend, and callers are single-writer by
// contract), and it prepares the next segment synchronously at rollover rather
// than in a background goroutine, so the backend sees a deterministic sequence
// of operations. Directory fsyncs go through fsys.ParentDirSync, delayed by
// opts.SyncLatency when set.
func OpenFSWithOptions(fsys walFS, walPath string, opts Options) (*Writer, error) { //nolint:gocritic // hugeParam: published signature, once per open
	return OpenFSCtx(context.Background(), fsys, walPath, opts)
}

// OpenFSCtx is [OpenFSWithOptions] with a context for the scan of the log, as [OpenCtx].
func OpenFSCtx(ctx context.Context, fsys walFS, walPath string, opts Options) (*Writer, error) { //nolint:gocritic // hugeParam: as [OpenFSWithOptions]
	if fsys == nil {
		return nil, fmt.Errorf("wal: OpenFS: nil filesystem")
	}
	if walPath == "" {
		return nil, fmt.Errorf("wal: OpenFS: empty path")
	}
	segSize, err := opts.segmentSize()
	if err != nil {
		return nil, err
	}
	version, err := opts.frameVersion()
	if err != nil {
		return nil, err
	}
	dirFsync := fsys.ParentDirSync
	if lat := opts.SyncLatency; lat != nil {
		dirFsync = func(p string) error {
			lat.wait()
			return fsys.ParentDirSync(p)
		}
	}
	bufBytes, err := opts.bufferBytes(version)
	if err != nil {
		return nil, err
	}
	storeID, err := opts.storeID(version)
	if err != nil {
		return nil, err
	}
	w, err := openSegmented(ctx, walPath, fsys, dirFsync, opts.SyncLatency, segSize, false, version, bufBytes, storeID, &opts)
	if err != nil {
		return nil, fmt.Errorf("wal: OpenFS %q: %w", walPath, err)
	}
	return w, nil
}
