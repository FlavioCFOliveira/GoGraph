package paged

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// names.go — the files of a store and their names are durable before an open returns, and so
// before the first commit is acknowledged (rmp #4053, #4054).
//
// An fsync of a file does not make its name durable; that takes an fsync of the directory. The
// rule covers every name from the parent of the store down to the files, and that of a symbolic
// link through which the store is opened. The control file proves it to an open: the process that
// published it had made all names durable before. It proves nothing of a name that was changed
// since: a store that is moved keeps the identity of its files. So every open syncs the directories
// that hold the name of the store and of its data files ([Components.syncMovedNames], rmp #4112);
// the log syncs the directory of the store and that of the segments.
//
//   - A creation ([bulk.Build]) and a copy ([Components.Backup], check.Repair) sync the names
//     before they publish the control file, and keep a mark in the directory until that is
//     durable. An open that finds the mark publishes the control file anew.
//   - A copy made by other means, such as cp, has a control file with another identity. Its
//     first open makes the files and their names durable here ([Components.secureCopy]), then
//     publishes a control file of its own. Nothing is acknowledged before that.
//
// # A first open that does not end
//
// An fsync that fails can lose what it should have written for good: every process still sees
// it, and later fsyncs succeed (docs/persistence.md §6). A process that is killed inside such an
// fsync leaves no report of the error. So a kill during an fsync has to count as a failure, but
// it need not be the end of the copy:
//
//   - The content of a file can be made durable all the same: written once more, with the bytes
//     that it holds, its pages are dirty again. The next open does so for the one file whose
//     fsync was not seen to succeed, in pieces, and goes on after the pieces that are done.
//     Checksums say whether the file still is what the first open read, and each piece
//     what this open read; pages that have left the cache meanwhile are gone, and the copy is
//     refused.
//   - The name of a file cannot be made anew without a moment at which the store looks damaged.
//     The four fsyncs of directories take milliseconds, after the contents. An open that ended
//     in them, or in which one failed, leaves a copy that the next one refuses.
//
// The state is in the directory pagefile.UnsyncedDir, as the names of empty directories in it.
// It needs no fsync: after a power failure, what can be read is what the disk holds. It counts for
// whoever finds it, whatever has been written over the copy since, by rsync for example, and
// wherever the directory is now: nothing tells for certain whether a file is another one.

const (
	// stateNames in pagefile.UnsyncedDir: the names of the files may be lost.
	stateNames = "names"
	// The state of a data file: its name, one of these, and a hexadecimal number.
	stateBegun = ".begun-" // digest: its fsync was begun
	stateAt    = ".at-"    // page: it is being written again, and is durable below that page
	stateDone  = ".done-"  // digest: it is durable with that content
	// stateLog, in pagefile.CopyDir: the end of the log, which the open writes again itself.
	stateLog = "log-"
)

// errCopyLost refuses a copy that may not be on the disk. It matches pagefile.ErrIOFailure.
func errCopyLost(dir string) error {
	return fmt.Errorf("paged: open %s: %w: the first open of a copy in this directory ended before it was on the disk, and parts of it can be lost, now or at a power failure; copy the store again from its source into an empty directory (when this directory is the only copy left, copy it without %s and %s in it, and check the new copy with gograph-check before you use it)",
		dir, pagefile.ErrIOFailure, pagefile.UnsyncedDir, pagefile.CopyDir)
}

// copyState is the state of the first open of a copy.
type copyState struct {
	fsys  pagefile.FS
	dirs  pagefile.DirFS
	dir   string // the real path of the store
	path  string // of the state directory
	names []string
}

// copyStateOf reads the state of this copy.
func (c *Components) copyStateOf(fsys pagefile.FS) (*copyState, error) {
	dirs, ok := fsys.(pagefile.DirFS)
	if !ok {
		return nil, fmt.Errorf("paged: open the copy %s: %T does not implement pagefile.DirFS", c.Dir, fsys)
	}
	s := &copyState{fsys: fsys, dirs: dirs, dir: claimdir.RealDir(c.Dir)}
	s.path = filepath.Join(s.dir, pagefile.UnsyncedDir)
	var err error
	if s.names, err = dirs.ReadDir(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("paged: read the state of a copy: %w", err)
	}
	return s, nil
}

func (s *copyState) set(name string) error {
	if err := s.fsys.MkdirAll(filepath.Join(s.path, name)); err != nil {
		return fmt.Errorf("paged: note the state of a copy: %w", pagefile.WrapDiskFull(err))
	}
	return nil
}

func (s *copyState) unset(name string) error {
	if err := s.fsys.Remove(filepath.Join(s.path, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("paged: note the state of a copy: %w", err)
	}
	return nil
}

// numbers returns the numbers noted for data file k under state.
func (s *copyState) numbers(k pagefile.FileKind, state string) (ns []uint64) {
	for _, name := range s.names {
		if v, ok := strings.CutPrefix(name, k.String()+state); ok {
			if n, err := strconv.ParseUint(v, 16, 64); err == nil {
				ns = append(ns, n)
			}
		}
	}
	return ns
}

// doubt says whether data file k, whose content has the digest now, is in doubt: its fsync was
// begun and not seen to succeed. Then a plain fsync may write nothing, and the file has to be
// written again, from page from. lost reports that the content is not the one that fsync had to
// write: another copy was written over it, or pages of it are gone, and writing it again
// would make that durable.
func (s *copyState) doubt(k pagefile.FileKind, digest uint64) (again bool, from uint64, lost bool) {
	done := s.numbers(k, stateDone)
	for _, n := range s.numbers(k, stateBegun) {
		if slices.Contains(done, n) {
			continue
		}
		if n != digest {
			return true, 0, true
		}
		again = true
	}
	if at := s.numbers(k, stateAt); again && len(at) > 0 {
		from = slices.Max(at)
	}
	return again, from, false
}

// begin notes that data file k is in doubt from now on, and then takes back what was noted about
// it before, how far it had been written again included.
func (s *copyState) begin(k pagefile.FileKind, digest uint64) error {
	begun := fmt.Sprintf("%s%s%x", k, stateBegun, digest)
	if err := s.set(begun); err != nil {
		return err
	}
	for _, name := range s.names {
		if strings.HasPrefix(name, k.String()+".") && name != begun {
			if err := s.unset(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkNames refuses a copy whose names may be lost. It writes nothing.
func (c *Components) checkNames(fsys pagefile.FS) error {
	s, err := c.copyStateOf(fsys)
	if err != nil {
		return err
	}
	if slices.Contains(s.names, stateNames) {
		return errCopyLost(c.Dir)
	}
	return nil
}

// syncMovedNames makes the names of a store that is no copy durable, once all checks of the open have
// passed: the store may have been moved, or a data file replaced by an equal one, and nobody
// has synced that.
func (c *Components) syncMovedNames(fsys pagefile.FS) error {
	if err := fsys.SyncDir(c.Files.Dir()); err != nil {
		return c.errName(c.Files.Dir(), err)
	}
	if err := c.syncAbove(fsys, filepath.Dir(claimdir.RealDir(c.Dir))); err != nil {
		return err
	}
	return c.syncLink(fsys)
}

// syncLink syncs the directory that holds the name of the store when that is a symbolic link.
func (c *Components) syncLink(fsys pagefile.FS) error {
	if dir := linkDir(c.Dir); dir != "" {
		return c.syncAbove(fsys, dir)
	}
	return nil
}

// fileSystemSyncer is a [pagefile.FS] that can sync all of a file system, which on Linux is
// [pagefile.OSFS].
type fileSystemSyncer interface{ SyncFileSystem(dir string) error }

// syncAbove makes the name of the store in dir, a directory above it, durable. The rights on dir
// and its kind are not the store's: they do not keep it from opening.
//
//   - dir may not be opened for reading, as with mode 0711. Then the whole file system of the store
//     is synced where that is possible. A name in another file system is not that of the store:
//     that one is the root of its own.
//   - The file system of dir is read-only, or knows no fsync of a directory. Nobody changes names there.
//
// Any other failure refuses the open.
func (c *Components) syncAbove(fsys pagefile.FS, dir string) error {
	err := fsys.SyncDir(dir)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrPermission):
		metrics.IncCounter("store.open.parent_denied", 1)
		if s, ok := fsys.(fileSystemSyncer); ok {
			if err := s.SyncFileSystem(claimdir.RealDir(c.Dir)); err != nil {
				return c.errName(dir, err)
			}
		}
		return nil
	case errors.Is(err, syscall.EINVAL), errors.Is(err, errors.ErrUnsupported), errors.Is(err, syscall.EROFS):
		metrics.IncCounter("store.open.parent_fixed", 1)
		return nil
	}
	return c.errName(dir, err)
}

func (c *Components) errName(dir string, err error) error {
	return fmt.Errorf("paged: open %s: sync the directory %s, which holds a name of the store: %w: %w", c.Dir, dir, pagefile.ErrIOFailure, err)
}

// linkDir returns the directory that holds the name dir when that is a symbolic link, or "".
func linkDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if fi, err := os.Lstat(abs); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		return ""
	}
	return filepath.Dir(abs)
}

// secureCopy makes the data files of a copy and every name durable, once all checks of the open
// have passed. The log, which ends at end, needs little here: the open writes the end of it
// again (wal.Options.Copied), and the checkpoint at its end leaves the rest behind.
//
// It leaves the mark of an unfinished copy (pagefile.CopyDir): the control file that the open
// publishes at its end may lose its name.
func (c *Components) secureCopy(ctx context.Context, fsys pagefile.FS, copied string, end int64) error {
	s, err := c.copyStateOf(fsys)
	if err != nil {
		return err
	}
	mark := filepath.Join(s.dir, pagefile.CopyDir)
	if err := s.checkLog(mark, end); err != nil {
		return errors.Join(errCopyLost(c.Dir), err)
	}
	for _, k := range pagefile.FileKinds() {
		if err := c.secureFile(ctx, s, k); err != nil {
			return err
		}
	}
	if err := c.secureLogMarker(fsys); err != nil {
		return err
	}
	if err := c.syncNames(s, copied); err != nil {
		return err
	}
	if err := fsys.MkdirAll(filepath.Join(mark, fmt.Sprintf("%s%x", stateLog, end))); err != nil {
		return errors.Join(fmt.Errorf("paged: mark a copy: %w", pagefile.WrapDiskFull(err)), s.unset(stateNames))
	}
	if err := s.dirs.RemoveAll(s.path); err != nil {
		return fmt.Errorf("paged: remove %s: %w", pagefile.UnsyncedDir, err)
	}
	return nil
}

// checkLog compares end, the end of the log, with the one that an earlier first open found and
// noted in the directory mark. An fsync that fails can lose the pages behind it.
func (s *copyState) checkLog(mark string, end int64) error {
	names, err := s.dirs.ReadDir(mark)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, name := range names {
		if v, ok := strings.CutPrefix(name, stateLog); ok {
			if n, err := strconv.ParseInt(v, 16, 64); err == nil && end < n {
				return fmt.Errorf("the log ends at %d, and ended at %d", end, n)
			}
		}
	}
	return nil
}

// secureFile makes data file k durable. A file that an earlier open has made durable is synced
// all the same, since it may be another one now: that costs nothing when it is not.
func (c *Components) secureFile(ctx context.Context, s *copyState, k pagefile.FileKind) error {
	digest := c.Files.Digest(k)
	again, from, lost := s.doubt(k, digest)
	if lost {
		return errCopyLost(c.Dir)
	}
	if err := s.begin(k, digest); err != nil {
		return err
	}
	var err error
	if again {
		last := from
		if from > 0 {
			// Another file with the same content may be here now, whose pages below from nobody has
			// synced. When this fsync fails, or the process ends in it, no note says that they are
			// durable, and the next open begins at page 0.
			if err := c.Files.File(k).Sync(); err != nil {
				return fmt.Errorf("paged: sync %s of a copy: %w: %w", k, pagefile.ErrIOFailure, err)
			}
			if err := s.set(fmt.Sprintf("%s%s%x", k, stateAt, from)); err != nil {
				return err
			}
		}
		err = c.Files.Rewrite(ctx, k, from, func(next uint64) error {
			if err := s.set(fmt.Sprintf("%s%s%x", k, stateAt, next)); err != nil {
				return err
			}
			old := last
			last = next
			return s.unset(fmt.Sprintf("%s%s%x", k, stateAt, old))
		})
		if errors.Is(err, pagefile.ErrCorrupt) {
			return errors.Join(errCopyLost(c.Dir), err)
		}
	} else if err = c.Files.File(k).Sync(); err != nil {
		err = fmt.Errorf("paged: sync %s of a copy: %w: %w", k, pagefile.ErrIOFailure, err)
	}
	if err != nil {
		return err
	}
	return s.set(fmt.Sprintf("%s%s%x", k, stateDone, digest))
}

// secureLogMarker writes the file that keeps older versions away from the store again.
func (c *Components) secureLogMarker(fsys pagefile.FS) error {
	f, err := fsys.OpenFile(c.WALPath, os.O_RDWR, pagefile.Buffered)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return nil // the open writes one, or needs none: no commit depends on it
	}
	if err != nil {
		return fmt.Errorf("paged: open a copy: %w", err)
	}
	fi, err := f.Stat()
	if err == nil {
		b := make([]byte, min(fi.Size(), pagefile.PageSize))
		if _, err = f.ReadAt(b, 0); err == nil || errors.Is(err, io.EOF) {
			if _, err = f.WriteAt(b, 0); err == nil {
				err = f.Sync()
			}
		}
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("paged: write %s of a copy again: %w: %w", filepath.Base(c.WALPath), pagefile.ErrIOFailure, err)
	}
	return nil
}

// syncNames makes every name of the copy durable. When one of its fsyncs fails, or the process
// ends in it, the state says so for the next open.
//
// Where files have no identity, every open sees a copy, also of a store that has commits. There a
// kill in these fsyncs must not shut the store, so only a failure that is seen is noted.
func (c *Components) syncNames(s *copyState, copied string) error {
	if copied != wal.CopyNoIdentity {
		if err := s.set(stateNames); err != nil {
			return err
		}
	}
	dir := s.dir
	for _, d := range [...]string{filepath.Join(dir, pagefile.PagesDir), filepath.Join(dir, filepath.Base(wal.SegmentDir(c.WALPath))), dir, filepath.Dir(dir)} {
		var err error
		if d == filepath.Dir(dir) {
			err = c.syncAbove(s.fsys, d)
		} else {
			err = s.fsys.SyncDir(d)
		}
		if err == nil {
			continue
		}
		err = fmt.Errorf("paged: sync the names of a copy: %w: %w", pagefile.ErrIOFailure, err)
		var pe *fs.PathError
		if errors.As(err, &pe) && pe.Op == "open" {
			return errors.Join(err, s.unset(stateNames)) // no fsync has failed
		}
		return errors.Join(err, s.set(stateNames))
	}
	return nil
}
