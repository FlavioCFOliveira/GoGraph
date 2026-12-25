package paged

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// names.go — the files of a store and their names are durable before an open returns, and so
// before the first commit is acknowledged (rmp #4053, #4054).
//
// An fsync of a file does not make its name durable; that takes an fsync of the directory. The
// rule covers every name from the parent of the store down to the files. What proves it to an
// open is the control file: the process that published it, at this place, had made all names
// durable before. So a control file that has the identity it recorded costs nothing here.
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
//     fsync was not seen to succeed, in pieces, and goes on after the files and the pieces that
//     are done. Checksums say whether the file still is what the first open read, and each piece
//     what this open read; pages that have left the cache meanwhile are gone, and the copy is
//     refused.
//   - The name of a file cannot be made anew without a moment at which the store looks damaged.
//     The four fsyncs of directories take milliseconds, after the contents. An open that ended
//     in them, or in which one failed, leaves a copy that the next one refuses.
//
// The state is in the directory stateName, as the names of empty directories in it. It needs
// no fsync: after a power failure, what can be read is what the disk holds.

const (
	// statePrefix begins the name of the state directory of a first open of a copy.
	statePrefix = ".unsynced-copy-"
	// stateNames in it: the names of the files may be lost.
	stateNames = "names"
	// The state of a data file: its name, one of these, and a number.
	stateBegun = ".begun-" // digest: its fsync was begun
	stateAt    = ".at-"    // page: it is being written again, and is durable below that page
	stateDone  = ".done-"  // 0: it is durable
	// stateLog, in pagefile.CopyDir: the end of the log, which the open writes again itself.
	stateLog = "log-"
)

// errCopyLost refuses a copy that may not be on the disk. It matches pagefile.ErrIOFailure.
func errCopyLost(dir string) error {
	return fmt.Errorf("paged: open %s: %w: the first open of this copy ended before the copy was on the disk, and a power failure could take parts of it away; copy the directory once more, to another place, and open the new copy",
		dir, pagefile.ErrIOFailure)
}

// copyState is the state directory of the first open of a copy.
type copyState struct {
	fsys pagefile.FS
	dirs pagefile.DirFS
	path string
}

// copyStateOf returns the state directory of this copy. Its name holds the identity of the
// control file, so a copy of the directory does not inherit the state, and the store has left it
// behind once it has published a control file of its own. Files without an identity are known by
// the path of the store instead.
func (c *Components) copyStateOf(fsys pagefile.FS, copied string) (*copyState, error) {
	dirs, ok := fsys.(pagefile.DirFS)
	if !ok {
		return nil, fmt.Errorf("paged: open the copy %s: %T does not implement pagefile.DirFS", c.Dir, fsys)
	}
	dir := claimdir.RealDir(c.Dir)
	h := fnv.New64a()
	_, _ = io.WriteString(h, dir) // a hash returns no error
	name := fmt.Sprintf("%spath-%x", statePrefix, h.Sum64())
	if copied != wal.CopyNoIdentity {
		var ids wal.IdentityFS = wal.OSIdentity{}
		if c.walLog != nil {
			ids, ok = c.walLog.(wal.IdentityFS)
		}
		if ok {
			if id, _, err := ids.Identity(wal.ControlPath(c.WALPath)); err == nil && id.Valid {
				name = fmt.Sprintf("%s%x-%x-%x", statePrefix, id.Inode, uint64(id.BirthSec), id.BirthNsec)
			}
		}
	}
	return &copyState{fsys: fsys, dirs: dirs, path: filepath.Join(dir, name)}, nil
}

func (s *copyState) list() ([]string, error) {
	names, err := s.dirs.ReadDir(s.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("paged: read the state of a copy: %w", err)
	}
	return names, nil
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

// file returns the state of data file k, "" when its fsync was never begun, and its number. Of
// two states, left by a kill between set and unset, the later one counts.
func (s *copyState) file(names []string, k pagefile.FileKind) (state string, n uint64) {
	for _, st := range [...]string{stateDone, stateAt, stateBegun} {
		found := false
		for _, name := range names {
			if v, ok := strings.CutPrefix(name, k.String()+st); ok {
				if x, err := strconv.ParseUint(v, 16, 64); err == nil {
					n, found = max(n, x), true
				}
			}
		}
		if found {
			return st, n
		}
	}
	return "", 0
}

// checkNames refuses a copy whose names may be lost. It writes nothing.
func (c *Components) checkNames(fsys pagefile.FS, copied string) error {
	s, err := c.copyStateOf(fsys, copied)
	if err != nil {
		return err
	}
	names, err := s.list()
	if err != nil {
		return err
	}
	if slices.Contains(names, stateNames) {
		return errCopyLost(c.Dir)
	}
	return nil
}

// secureCopy makes the data files of a copy and every name durable, once all checks of the open
// have passed. The log, which ends at end, needs little here: the open writes the end of it
// again (wal.Options.Copied), and the checkpoint at its end leaves the rest behind.
//
// It leaves the mark of an unfinished copy (pagefile.CopyDir): the control file that the open
// publishes at its end may lose its name.
func (c *Components) secureCopy(ctx context.Context, fsys pagefile.FS, copied string, end int64) error {
	s, err := c.copyStateOf(fsys, copied)
	if err != nil {
		return err
	}
	names, err := s.list()
	if err != nil {
		return err
	}
	mark := filepath.Join(filepath.Dir(s.path), pagefile.CopyDir)
	if err := s.checkLog(mark, end); err != nil {
		return errors.Join(errCopyLost(c.Dir), err)
	}
	for _, k := range pagefile.FileKinds() {
		if err := c.secureFile(ctx, s, names, k); err != nil {
			return err
		}
	}
	if err := c.secureLogMarker(fsys); err != nil {
		return err
	}
	if err := c.syncNames(s, copied); err != nil {
		return err
	}
	if err := fsys.MkdirAll(filepath.Join(mark, stateLog+strconv.FormatInt(end, 16))); err != nil {
		return errors.Join(fmt.Errorf("paged: mark a copy: %w", pagefile.WrapDiskFull(err)), s.unset(stateNames))
	}
	return s.removeAll()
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

// secureFile makes data file k durable.
func (c *Components) secureFile(ctx context.Context, s *copyState, names []string, k pagefile.FileKind) error {
	done := k.String() + stateDone + "0"
	digest := c.Files.Digest(k)
	begun := func(n uint64) string { return k.String() + stateBegun + strconv.FormatUint(n, 16) }
	at := func(n uint64) string { return k.String() + stateAt + strconv.FormatUint(n, 16) }
	switch state, n := s.file(names, k); state {
	case stateDone:
		return nil
	case "":
		if err := s.set(begun(digest)); err != nil {
			return err
		}
		if err := c.Files.File(k).Sync(); err != nil {
			return fmt.Errorf("paged: sync %s of a copy: %w: %w", k, pagefile.ErrIOFailure, err)
		}
	default:
		if !slices.Contains(names, begun(digest)) {
			return errCopyLost(c.Dir)
		}
		if state != stateAt {
			n = 0
		}
		last := ""
		if err := c.Files.Rewrite(ctx, k, n, func(next uint64) error {
			if err := s.set(at(next)); err != nil {
				return err
			}
			if last != "" {
				if err := s.unset(last); err != nil {
					return err
				}
			}
			last = at(next)
			return nil
		}); errors.Is(err, pagefile.ErrCorrupt) {
			return errors.Join(errCopyLost(c.Dir), err)
		} else if err != nil {
			return err
		}
	}
	return s.set(done)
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
	dir := filepath.Dir(s.path)
	for _, d := range [...]string{filepath.Join(dir, pagefile.PagesDir), filepath.Join(dir, filepath.Base(wal.SegmentDir(c.WALPath))), dir, filepath.Dir(dir)} {
		err := s.fsys.SyncDir(d)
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

// removeAll removes the state, and those that came with the files of another copy.
func (s *copyState) removeAll() error {
	dir := filepath.Dir(s.path)
	names, err := s.dirs.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("paged: list %s: %w", dir, err)
	}
	for _, n := range names {
		if strings.HasPrefix(n, statePrefix) {
			if err := s.dirs.RemoveAll(filepath.Join(dir, n)); err != nil {
				return fmt.Errorf("paged: remove %s: %w", n, err)
			}
		}
	}
	return nil
}
