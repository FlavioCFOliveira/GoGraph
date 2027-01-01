package claimdir

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Exists reports whether path exists on fsys, without following a link. A name that the file
// system cannot hold is absent.
func Exists(fsys pagefile.FS, path string) (bool, error) {
	if dirs, ok := fsys.(pagefile.DirFS); ok {
		if _, osfs := fsys.(*pagefile.OSFS); !osfs {
			names, err := dirs.ReadDir(filepath.Dir(path))
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return slices.Contains(names, filepath.Base(path)), err
		}
	}
	// Not by a listing: the parent may not be readable.
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) {
		return false, nil
	}
	return err == nil, err
}
