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
}

// Claim takes dir, whose log will have the base name walBase, and creates it when it is
// absent; its parent must exist. source is the directory of the store to copy. On the
// files of the operating system (osFiles) it takes the lock of the store to be, which
// decides between two callers; another file system has no locks.
//
// Only the caller that got the lock owns the directory. One that fails changes nothing,
// except that an empty directory may stay behind.
func Claim(fsys pagefile.FS, dir, walBase, source string, osFiles bool) (*Dir, error) {
	dirs, ok := fsys.(pagefile.DirFS)
	if !ok {
		return nil, errors.New("the file system of the store cannot list a directory (pagefile.DirFS)")
	}
	if inside(dir, source, osFiles) {
		return nil, fmt.Errorf("%w: %s is inside %s", ErrTarget, dir, source)
	}
	d := &Dir{fsys: fsys, dirs: dirs, path: dir, wal: filepath.Join(dir, walBase)}
	names, err := dirs.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		parent := filepath.Dir(filepath.Clean(dir))
		if _, err := dirs.ReadDir(parent); err != nil {
			return nil, fmt.Errorf("parent of the target directory: %w", err)
		}
		if err := fsys.MkdirAll(dir); err != nil {
			return nil, err
		}
		if err := fsys.SyncDir(parent); err != nil {
			return nil, err
		}
		d.made = true
	case err != nil:
		return nil, err
	case len(names) > 0:
		return nil, fmt.Errorf("%w: %s holds %s", ErrTarget, dir, names[0])
	}
	if !osFiles {
		return d, nil
	}
	if d.lock, err = wal.LockDir(d.wal); err != nil {
		return nil, err
	}
	// Somebody else may have used the directory between the look and the lock. From here on
	// everything in it is ours.
	names, err = dirs.ReadDir(dir)
	if i := slices.IndexFunc(names, func(n string) bool { return n != filepath.Base(wal.LockPath(d.wal)) }); err == nil && i >= 0 {
		err = fmt.Errorf("%w: %s holds %s", ErrTarget, dir, names[i])
	}
	if err != nil {
		d.lock.Unlock()
		return nil, err
	}
	return d, nil
}

// Release gives up the lock; what is in the directory stays.
func (d *Dir) Release() { d.lock.Unlock() }

// Discard removes the files of the store that the caller began, then the directory when
// [Claim] created it. It runs before [Dir.Release]. A file of anybody else stays, and so
// does every directory that holds one; the error says so.
func (d *Dir) Discard() error {
	var errs []error
	remove := func(p string) {
		if err := d.fsys.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	// The control file first: without it nothing is left that looks like a store.
	remove(wal.ControlPath(d.wal))
	remove(wal.ControlPath(d.wal) + ".tmp")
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
	remove(wal.LockPath(d.wal))
	if d.made {
		remove(d.path)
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
