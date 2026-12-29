// Package claimdir takes an absent or empty directory for a new store, for a backup and for
// a repaired copy, so that two processes cannot take the same one, and gives it back
// without touching anything of somebody else.
package claimdir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ErrTarget reports a directory that cannot be taken: it is not empty, or lies inside the
// store that is to be copied.
var ErrTarget = errors.New("the target directory is not absent or empty, or lies inside the store")

// Dir is a directory taken by [Claim].
//
// Concurrency: it belongs to one goroutine.
type Dir struct {
	fsys pagefile.FS
	dirs pagefile.DirFS // fsys
	path string         // of the directory
	wal  string         // base path of its log
	lock *wal.DirLock
	made bool // this call created the directory
	lost bool // the fsync that makes the name of the directory durable failed
}

// maxLinks bounds the links that [RealDir] follows itself.
const maxLinks = 40

// RealDir returns the absolute path of dir without symbolic links, so that [filepath.Dir] of it
// is the directory that holds its name: not so for ".", or for a link to a directory. The last
// element need not exist, nor what a link leads to at the end: a migration can have moved that
// away. A path that the operating system does not know, that of a file system in memory, is only
// cleaned.
func RealDir(dir string) string {
	path, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	for range maxLinks {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return resolved
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			break
		}
		path = filepath.Join(parent, filepath.Base(path))
		to, err := os.Readlink(path)
		if err != nil {
			return path // no link
		}
		if !filepath.IsAbs(to) {
			to = filepath.Join(parent, to)
		}
		path = to
	}
	return filepath.Clean(dir)
}

// Follow returns the directory that a user names with dir: what it leads to when it is a symbolic
// link, and else dir as it is. Whoever makes or replaces a store calls it once, at the entry, and
// uses only the result: no link may stand in a store, but the directory itself may be one
// (rmp #4140). A link that leads nowhere, to a disk that is not mounted for example, is an error;
// path is then where it leads.
func Follow(dir string) (path string, err error) {
	if fi, err := os.Lstat(filepath.Clean(dir)); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		return dir, nil //nolint:nilerr // whoever uses dir finds the error, or makes it
	}
	path = RealDir(dir)
	if _, err := os.Stat(path); err != nil {
		return path, fmt.Errorf("%s is a symbolic link that leads to no directory: %w", dir, err)
	}
	return path, nil
}

// RootHint returns what to add to the refusal of a directory that holds names, and is not empty for
// that: the root of a file system can hold a directory that its maker put there. A store does not
// go beside that one. It could not be renamed, as a restore and a migration do, and when the disk
// is not mounted, an open would make an empty store below the mount point.
func RootHint(names []string) string {
	if slices.Contains(names, "lost+found") {
		return " (lost+found: it is the root of a file system; name a directory in it)"
	}
	return ""
}

// CheckParent fails when the directory that is to hold the name dir does not exist, or cannot be
// read. It may be a symbolic link: what lies above a store is not part of it.
func CheckParent(dirs pagefile.DirFS, dir string) error {
	parent := filepath.Dir(filepath.Clean(dir))
	_, err := dirs.ReadDir(parent)
	if errors.Is(err, syscall.ELOOP) {
		_, err = dirs.ReadDir(RealDir(parent))
	}
	return err
}

// Renew makes the name of dir anew, by renaming it away and back, and durable. A process that
// was killed in the fsync of its parent leaves a directory that every process sees, that a
// power failure takes away, and that a later fsync does not save (rmp #4053). dir holds a
// mark, so a crash in between leaves nothing of value under the other name.
func Renew(fsys pagefile.FS, dir string) error {
	dir = RealDir(dir)
	aside, err := asideName(dir)
	if err != nil {
		return err
	}
	if err := fsys.Rename(dir, aside); err != nil {
		return err
	}
	if err := fsys.Rename(aside, dir); err != nil {
		return err
	}
	return fsys.SyncDir(filepath.Dir(dir))
}

// RemoveAside removes dir, which the caller has created, with all in it. It renames it first:
// at no moment is there a directory of that name without the mark in it.
func RemoveAside(fsys pagefile.FS, dirs pagefile.DirFS, dir string) error {
	dir = RealDir(dir)
	aside, err := asideName(dir)
	if err != nil {
		return err
	}
	if err := fsys.Rename(dir, aside); err != nil {
		return err
	}
	return dirs.RemoveAll(aside)
}

// asideName returns a new name beside dir.
func asideName(dir string) (string, error) {
	id, err := wal.NewID()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.failed-%016x", filepath.Clean(dir), id), nil
}

// taken returns the first of the names in a target directory that keeps it from being used,
// or "". An earlier copy that was cut before it wrote anything, or that has been cleaned up by
// hand, leaves its mark, and with it perhaps the lock file: neither stands in the way. Nor does
// the lock file once the caller holds the lock.
func taken(names []string, lockName string, locked bool) string {
	locked = locked || slices.Contains(names, pagefile.CopyDir)
	for _, n := range names {
		if n != pagefile.CopyDir && (n != lockName || !locked) {
			return n
		}
	}
	return ""
}

// begin marks the directory as an unfinished copy, durably, before any file of the store is
// written: an open that finds the mark and no control file says so (rmp #4045). The name of
// the directory itself becomes durable after the mark is in it, so a directory whose name was
// lost always holds one. again says that the mark was there before.
func (d *Dir) begin(again bool) error {
	if err := d.fsys.MkdirAll(filepath.Join(d.path, pagefile.CopyDir)); err != nil {
		return err
	}
	if err := d.fsys.SyncDir(d.path); err != nil {
		return err
	}
	var err error
	if again {
		err = Renew(d.fsys, d.path)
	} else {
		err = d.fsys.SyncDir(filepath.Dir(RealDir(d.path)))
	}
	d.lost = err != nil
	return err
}

// Finish removes the mark of an unfinished copy. The caller has made the control file of the
// store durable, and with it the copy complete: the next open removes a mark that stays.
func (d *Dir) Finish() { _ = d.dirs.RemoveAll(filepath.Join(d.path, pagefile.CopyDir)) }

// Claim takes dir, whose log will have the base name walBase, and creates it when it is
// absent; it may hold nothing but the mark of an unfinished copy; its parent must exist. source is the directory of the store to copy. On the
// files of the operating system (osFiles) it takes the lock of the store to be, which
// decides between two callers; another file system has no locks.
//
// Only the caller that got the lock owns the directory. One that fails changes nothing,
// except that an empty directory may stay behind.
//
// dir may be a symbolic link to the directory; [Dir.Path] is that directory.
func Claim(fsys pagefile.FS, dir, walBase, source string, osFiles bool) (*Dir, error) {
	dirs, ok := fsys.(pagefile.DirFS)
	if !ok {
		return nil, errors.New("the file system of the store cannot list a directory (pagefile.DirFS)")
	}
	if inside(dir, source, osFiles) {
		return nil, fmt.Errorf("%w: %s is inside %s", ErrTarget, dir, source)
	}
	if osFiles {
		var err error
		if dir, err = Follow(dir); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrTarget, err)
		}
	}
	d := &Dir{fsys: fsys, dirs: dirs, path: dir, wal: filepath.Join(dir, walBase)}
	lockName := filepath.Base(wal.LockPath(d.wal))
	names, err := dirs.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := CheckParent(dirs, dir); err != nil {
			return nil, fmt.Errorf("parent of the target directory: %w", err)
		}
		if err := fsys.MkdirAll(dir); err != nil {
			return nil, err
		}
		d.made = true
	case err != nil:
		return nil, err
	case taken(names, lockName, false) != "":
		return nil, fmt.Errorf("%w: %s holds %s%s", ErrTarget, dir, taken(names, lockName, false), RootHint(names))
	}
	again := slices.Contains(names, pagefile.CopyDir)
	if !osFiles {
		if err := d.begin(again); err != nil {
			return nil, errors.Join(err, d.Discard())
		}
		return d, nil
	}
	if d.lock, err = wal.LockDir(d.wal); err != nil {
		return nil, err
	}
	// Somebody else may have used the directory between the look and the lock. From here on
	// everything in it is ours.
	names, err = dirs.ReadDir(dir)
	if n := taken(names, lockName, true); err == nil && n != "" {
		err = fmt.Errorf("%w: %s holds %s", ErrTarget, dir, n)
	}
	if err != nil {
		d.lock.Unlock()
		return nil, err
	}
	if err := d.begin(again || slices.Contains(names, pagefile.CopyDir)); err != nil {
		err = errors.Join(err, d.Discard())
		d.lock.Unlock()
		return nil, err
	}
	return d, nil
}

// Path returns the path of the directory, which is not a symbolic link.
func (d *Dir) Path() string { return d.path }

// Release gives up the lock; what is in the directory stays.
func (d *Dir) Release() { d.lock.Unlock() }

// Discard removes the files of the store that the caller began, then the directory when
// [Claim] created it. It runs before [Dir.Release]. A file of anybody else stays, and so
// does every directory that holds one; the error says so. The mark of an unfinished copy goes
// last, when the rest is durably gone, so that a crash leaves nothing that looks like a
// damaged store.
//
// When the control file cannot be removed, or its removal not be made durable, it stops there: the
// rest and the mark stay, for another call of Discard or for whoever removes the directory.
func (d *Dir) Discard() error {
	var errs []error
	remove := func(p string) {
		if err := d.fsys.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	// The control file first: without it nothing is left that looks like a store. While it is
	// there, nothing else goes, or an open would report a damaged store (rmp #4140).
	remove(wal.ControlPath(d.wal))
	if len(errs) > 0 {
		return fmt.Errorf("remove the unfinished copy: its files stay in %s: %w", d.path, errs[0])
	}
	remove(wal.ControlPath(d.wal) + ".tmp")
	// And durably: a power failure could bring it back beside files that are gone (rmp #4121). So
	// nothing else goes when that fails (rmp #4133).
	if err := d.fsys.SyncDir(d.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the unfinished copy: its other files stay in %s: %w", d.path, errors.Join(append(errs, err)...))
	}
	segs := wal.SegmentDir(d.wal)
	names, err := d.dirs.ReadDir(segs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, n := range names {
		if strings.HasSuffix(n, ".wal") {
			remove(filepath.Join(segs, n))
		}
	}
	remove(segs)
	pages := filepath.Join(d.path, pagefile.PagesDir)
	for _, k := range pagefile.FileKinds() {
		remove(filepath.Join(pages, k.String()))
	}
	remove(pages)
	if err := d.fsys.SyncDir(d.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	if d.lost {
		// The name of the directory may be lost. So the mark stays in it, and whoever takes the
		// directory next makes the name anew.
		if names, err := d.dirs.ReadDir(d.path); d.made && len(errs) == 0 && err == nil && taken(names, filepath.Base(wal.LockPath(d.wal)), true) == "" {
			if err := RemoveAside(d.fsys, d.dirs, d.path); err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		if len(errs) == 0 {
			// With what the open of an earlier copy may have noted in it.
			if err := d.dirs.RemoveAll(filepath.Join(d.path, pagefile.CopyDir)); err != nil {
				errs = append(errs, err)
			}
		}
		remove(wal.LockPath(d.wal))
		if d.made {
			remove(d.path)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("remove the unfinished copy: %w", err)
	}
	return nil
}

// inside reports whether dir is source, or would lie in it.
func inside(dir, source string, osFiles bool) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	src, err := filepath.Abs(source)
	if err != nil {
		src = filepath.Clean(source)
	}
	if rel, err := filepath.Rel(src, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	if !osFiles {
		return false
	}
	// The names may differ and mean the same place: symbolic links, or letters of another
	// case. So the files themselves are compared, on the way up from the part that exists.
	want, err := os.Stat(src)
	if err != nil {
		return false
	}
	p := abs
	for {
		if q, err := filepath.EvalSymlinks(p); err == nil {
			p = q
			break
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		p = up
	}
	for {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, want) {
			return true
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		p = up
	}
}
