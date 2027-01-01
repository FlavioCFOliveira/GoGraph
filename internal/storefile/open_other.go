//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package storefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// These platforms, Windows above all, have no open that refuses a link and none that opens below a
// directory that is held. So the names are looked at first, and the file that was opened is then
// compared with what they stand for.

func openFile(path string, flag int, below bool) (*os.File, error) {
	if below {
		dir := filepath.Dir(path)
		fi, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if err := Kind(dir, fi.Mode(), true); err != nil {
			return nil, err
		}
	}
	fi, err := os.Lstat(path)
	if err == nil && flag&os.O_EXCL == 0 {
		err = Kind(path, fi.Mode(), false)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, flag&^os.O_TRUNC, 0o600) //nolint:gosec // G304: a file of the store that the caller names
	if err != nil {
		return nil, err
	}
	if err = same(f, path, false); err == nil && flag&os.O_TRUNC != 0 {
		err = f.Truncate(0)
	}
	if err != nil {
		_ = f.Close() // nothing was written
		return nil, err
	}
	return f, nil
}

// same refuses f when path is a link, or names another file than f.
func same(f *os.File, path string, dir bool) error {
	held, err := f.Stat()
	if err != nil {
		return err
	}
	named, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := errors.Join(Kind(path, named.Mode(), dir), Kind(path, held.Mode(), dir)); err != nil {
		return err
	}
	if !os.SameFile(held, named) {
		return &Error{Path: path, Found: "another file than a moment ago", Want: "the file that was opened"}
	}
	return nil
}

func openDir(dir string, follow bool) (*os.File, error) {
	look := os.Lstat
	if follow {
		look = os.Stat
	}
	fi, err := look(dir)
	if err != nil {
		return nil, err
	}
	if err := Kind(dir, fi.Mode(), true); err != nil {
		return nil, err
	}
	f, err := os.Open(dir) //nolint:gosec // G304: a directory of the store that the caller names
	if err != nil {
		return nil, err
	}
	if !follow {
		if err := same(f, dir, true); err != nil {
			_ = f.Close() // read only
			return nil, err
		}
	}
	return f, nil
}
