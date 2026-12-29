package bulk

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// build_fs.go — the filesystem seam of a build (sprint 384 task 3640).
//
// Every file and directory operation of a build goes through one resolved
// filesystem: BuildOptions.FS for the target, the staging and scratch
// directories, the data files and the scratch files, and BuildOptions.WALFS
// for the WAL and its publication. Nil fields select the operating system:
// pagefile.NewOSFS(nil) for the first, wal.OpenWithOptions (with its OS lock)
// and the data filesystem's renames and directory fsyncs for the second. A
// non-nil FS must also implement pagefile.DirFS (directory listing and
// recursive removal); Build refuses one that does not before any operation
// reaches it, instead of falling back to the operating system.
//
// Scratch files (sort runs, the node spool, the per-node adjacency spill)
// are created O_CREATE|O_EXCL with names <kind>-<n>.<ext> from a per-build
// counter under the build's private scratch directory, and read and written
// through a positional adapter over pagefile.File. They are never fsynced:
// a crash discards the whole uncommitted build.

// buildFS is the resolved filesystem of one build. It is immutable after
// newBuildFS and safe for concurrent use when its filesystems are.
type buildFS struct {
	data pagefile.FS
	dirs pagefile.DirFS
	// wal is the WAL filesystem; nil opens the WAL on the operating system.
	wal paged.WALFS
}

// newBuildFS resolves the filesystems of opts.
func newBuildFS(opts *BuildOptions) (*buildFS, error) {
	data := opts.FS
	if data == nil {
		data = pagefile.NewOSFS(nil)
	}
	dirs, ok := data.(pagefile.DirFS)
	if !ok {
		return nil, fmt.Errorf("%w: BuildOptions.FS (%T) does not implement pagefile.DirFS", ErrInvalidInput, data)
	}
	return &buildFS{data: data, dirs: dirs, wal: opts.WALFS}, nil
}

// openWAL opens or creates the build's WAL at walPath.
func (f *buildFS) openWAL(walPath string, opts wal.Options) (*wal.Writer, error) { //nolint:gocritic // hugeParam: once per open
	if f.wal != nil {
		return wal.OpenFSWithOptions(f.wal, walPath, opts)
	}
	return wal.OpenWithOptions(walPath, opts)
}

// renameWAL moves a WAL file or directory onto newPath.
func (f *buildFS) renameWAL(oldPath, newPath string) error {
	if f.wal != nil {
		return f.wal.Rename(oldPath, newPath)
	}
	return f.data.Rename(oldPath, newPath)
}

// syncWALDir fsyncs dir, the directory holding the published WAL.
func (f *buildFS) syncWALDir(dir string) error {
	if f.wal != nil {
		return f.wal.ParentDirSync(wal.ControlPath(filepath.Join(dir, walBaseName)))
	}
	return f.data.SyncDir(dir)
}

// createFS is the filesystem that creates the data files. The builder has made the name of the
// store directory durable already, so its parent is not synced again.
type createFS struct {
	pagefile.FS
	parent string
}

func (f createFS) SyncDir(dir string) error {
	if dir == f.parent {
		return nil
	}
	return f.FS.SyncDir(dir)
}

// exists reports whether path exists, without following a link.
func (f *buildFS) exists(path string) (bool, error) { return claimdir.Exists(f.data, path) }

// list lists dir without the mark of a migration, which is there before the build.
func (f *buildFS) list(dir string) ([]string, error) {
	names, err := f.dirs.ReadDir(dir)
	return slices.DeleteFunc(names, func(n string) bool { return n == pagefile.MigrationBuilding }), err
}

// target is the locked directory of a build.
type target struct {
	dir  string       // no symbolic link, on the operating system
	lock *wal.DirLock // nil through a WAL filesystem, which has no lock
	// created and madeLock report whether the build made the directory and the lock
	// file in it.
	created, madeLock bool
}

// prepareTarget checks that dir is absent or an empty directory, creating it (its
// parent must exist) when absent, and takes the lock of the store it will hold, which
// the build keeps until it ends. A creation that is running, or a store that is open,
// in dir fails with wal.ErrWALLocked. The directory is empty while the lock is held:
// whatever the build removes when it fails is its own (rmp #3993). A target that is a
// file is refused with ErrTargetNotEmpty, and one beside which the data of a store stands with
// [ErrDataBeside]. named may be a symbolic link to the directory (rmp #4140).
func (f *buildFS) prepareTarget(named string) (t target, err error) {
	dir := named
	if f.wal == nil {
		if dir, err = claimdir.Follow(named); err != nil {
			return t, fmt.Errorf("%w: %w", ErrTargetNotEmpty, err)
		}
	}
	t.dir = dir
	lockPath := wal.LockPath(filepath.Join(dir, walBaseName))
	names, err := f.list(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && (len(names) == 0 || len(names) == 1 && names[0] == filepath.Base(lockPath)) {
		if err := claimdir.CheckBeside(f.exists, named); err != nil {
			return t, fmt.Errorf("bulk: build target: %w", err)
		}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := claimdir.CheckParent(f.dirs, dir); err != nil {
			return t, fmt.Errorf("bulk: create build target: parent: %w", err)
		}
		// The mark of the creation goes into it before its name is made durable (builder.open).
		if err := f.data.MkdirAll(dir); err != nil {
			return t, fmt.Errorf("bulk: create build target: %w", err)
		}
		t.created = true
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
		return t, fmt.Errorf("%w: %s", ErrTargetNotEmpty, dir)
	case err != nil:
		return t, fmt.Errorf("bulk: build target: %w", err)
	}
	if f.wal != nil {
		if len(names) != 0 {
			return t, errNotEmpty(dir, names)
		}
		return t, nil
	}
	t.madeLock = !slices.Contains(names, filepath.Base(lockPath))
	if t.madeLock && len(names) != 0 {
		return t, errNotEmpty(dir, names) // not a store: leave no lock file in it
	}
	if t.lock, err = wal.LockDir(filepath.Join(dir, walBaseName)); err != nil {
		return t, fmt.Errorf("bulk: build target %s: %w", dir, err)
	}
	// Only now does nobody else change the directory.
	names, err = f.list(dir)
	if err != nil {
		err = fmt.Errorf("bulk: build target: %w", err)
	} else if len(names) > 1 || len(names) == 1 && names[0] != filepath.Base(lockPath) {
		err = errNotEmpty(dir, names)
	}
	if err != nil {
		t.lock.Unlock()
		return t, err
	}
	return t, nil
}

// errNotEmpty refuses the directory dir, which holds names.
func errNotEmpty(dir string, names []string) error {
	return fmt.Errorf("%w: %s%s", ErrTargetNotEmpty, dir, claimdir.RootHint(names))
}

// scratchSpace is the build's private scratch directory on its filesystem.
// It is safe for concurrent use: names come from an atomic counter.
type scratchSpace struct {
	fs  pagefile.FS
	dir string
	seq atomic.Uint64
}

// newScratch returns the scratch space dir on fsys.
func newScratch(fsys pagefile.FS, dir string) *scratchSpace {
	return &scratchSpace{fs: fsys, dir: dir}
}

// create creates a new scratch file <kind>-<n>.<ext>, open for reading and
// writing at position 0.
func (s *scratchSpace) create(kind, ext string) (*scratchFile, error) {
	path := filepath.Join(s.dir, kind+"-"+strconv.FormatUint(s.seq.Add(1), 10)+"."+ext)
	f, err := s.fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, pagefile.Buffered)
	if err != nil {
		return nil, err
	}
	return &scratchFile{f: f, path: path}, nil
}

// open opens the scratch file at path read-only, at position 0.
func (s *scratchSpace) open(path string) (*scratchFile, error) {
	f, err := s.fs.OpenFile(path, os.O_RDONLY, pagefile.Buffered)
	if err != nil {
		return nil, err
	}
	return &scratchFile{f: f, path: path}, nil
}

// remove deletes the scratch file at path; an absent file is not an error.
func (s *scratchSpace) remove(path string) error {
	if err := s.fs.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// scratchFile is an open scratch file with a position: io.Reader, io.Writer
// and io.Seeker over the positional I/O of a pagefile.File. It is owned by
// one goroutine and not safe for concurrent use.
type scratchFile struct {
	f    pagefile.File
	path string
	off  int64
}

// Write writes p at the position and advances it.
func (s *scratchFile) Write(p []byte) (int, error) {
	n, err := s.f.WriteAt(p, s.off)
	s.off += int64(n)
	return n, err
}

// Read reads up to len(p) bytes at the position and advances it; io.EOF
// only when no byte is left.
func (s *scratchFile) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := s.f.ReadAt(p, s.off)
	s.off += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// Seek sets the position for the next Read or Write.
func (s *scratchFile) Seek(offset int64, whence int) (int64, error) {
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = s.off
	case io.SeekEnd:
		fi, err := s.f.Stat()
		if err != nil {
			return 0, err
		}
		base = fi.Size()
	default:
		return 0, fmt.Errorf("bulk: seek %s: invalid whence %d", s.path, whence)
	}
	if offset < -base {
		return 0, fmt.Errorf("bulk: seek %s: negative position", s.path)
	}
	s.off = base + offset
	return s.off, nil
}

// Truncate resizes the file to size bytes; the position is unchanged.
func (s *scratchFile) Truncate(size int64) error { return s.f.Truncate(size) }

// Close closes the file.
func (s *scratchFile) Close() error { return s.f.Close() }
