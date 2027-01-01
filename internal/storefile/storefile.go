// Package storefile opens the files and directories of a store by their names.
//
// A store directory can come from somebody else: an archive, a copy, a shared disk. A named pipe
// in the place of a file would then block the open for ever, and a symbolic link would lead reads
// and writes out of the store. Every open here returns without waiting for anybody, and refuses,
// with an [*Error] that names the path, what is not what the store put there. It judges the
// descriptor that it returns, not the name, so nothing can be exchanged between the look and the
// use (rmp #4125).
//
// The directory of the store itself may be a symbolic link: the caller chose that path. What lies
// below it may not.
//
// os.Root does not do this: it follows the links that stay inside the root, also from one data
// file to another, it blocks on a named pipe, and it would have to be passed through the
// path-based file system interfaces of store/pagefile and store/wal.
//
// Concurrency: every function is safe for concurrent use.
package storefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrUnsafe is wrapped by [*Error].
var ErrUnsafe = errors.New("store: a file of the store is not what the store put there")

// Error reports a path of a store that holds something else than the file or the directory that
// the store keeps there: a symbolic link, a named pipe, a device, a socket, a directory in the
// place of a file or the reverse, or a temporary file with a second hard link. Nothing was
// written. It wraps [ErrUnsafe], syscall.ELOOP for a link, and syscall.ENOTDIR for a file in the
// place of a directory.
//
// Concurrency: an Error is read-only once returned and safe for concurrent reads.
type Error struct {
	// Path is the path that was refused.
	Path string
	// Found says what is there, and Want what belongs there.
	Found, Want string
	errno       error // may be nil
}

// Error implements error.
func (e *Error) Error() string {
	s := fmt.Sprintf("store: %s is %s, not %s", e.Path, e.Found, e.Want)
	if errors.Is(e.errno, syscall.ELOOP) {
		s += "; no link may stand in a store: to keep one on another disk, link its whole directory to one there"
	}
	return s
}

// Unwrap returns [ErrUnsafe] and the error of the system that fits.
func (e *Error) Unwrap() []error {
	if e.errno == nil {
		return []error{ErrUnsafe}
	}
	return []error{ErrUnsafe, e.errno}
}

const (
	wantFile = "a regular file"
	wantDir  = "a directory"
)

// Kind returns an [*Error] when mode is not that of a directory, with dir set, or of a regular
// file, and else nil.
func Kind(path string, mode fs.FileMode, dir bool) error {
	switch {
	case dir && mode.IsDir(), !dir && mode.IsRegular():
		return nil
	}
	e := &Error{Path: path, Want: wantFile}
	if dir {
		e.Want, e.errno = wantDir, syscall.ENOTDIR
	}
	switch {
	case mode&fs.ModeSymlink != 0:
		e.Found, e.errno = "a symbolic link", syscall.ELOOP
	case mode.IsDir():
		e.Found = wantDir
	case mode.IsRegular():
		e.Found = "a file"
	case mode&fs.ModeNamedPipe != 0:
		e.Found = "a named pipe"
	case mode&fs.ModeSocket != 0:
		e.Found = "a socket"
	case mode&fs.ModeDevice != 0:
		e.Found = "a device"
	default:
		e.Found = "a special file"
	}
	return e
}

// refusal returns the [*Error] of what stands at path after err, the error of its open, or err
// when the kind of the file does not explain it. Nothing depends on this second look but the text.
func refusal(path string, dir bool, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, lerr := os.Lstat(path); lerr == nil {
		if kerr := Kind(path, fi.Mode(), dir); kerr != nil {
			return kerr
		}
	}
	return err
}

// OpenFile opens the file at path as os.OpenFile does with mode 0600, and returns it only when it
// is a regular file. With os.O_TRUNC the file may have no second hard link, which would lead out
// of the store. The directory of a data file or a log segment may not be a symbolic link either.
func OpenFile(path string, flag int) (*os.File, error) { return openFile(path, flag, inside(path)) }

// inside reports whether path is that of a data file (pages/nodes.bin) or of a segment of the log
// (wal.d/0000000000000001.wal). The directory of any other file is that of the store, or one that
// the caller made.
func inside(path string) bool {
	dir := filepath.Base(filepath.Dir(path))
	switch filepath.Ext(path) {
	case ".bin":
		return dir == "pages" || dir == "pages.tmp"
	case ".wal":
		return strings.HasSuffix(dir, ".d")
	}
	return false
}

// OpenBelow is [OpenFile] for a file whose directory may not be a symbolic link, whatever its name.
func OpenBelow(path string, flag int) (*os.File, error) { return openFile(path, flag, true) }

// OpenDir opens the directory dir for reading its entries. It may be a symbolic link only with
// follow.
func OpenDir(dir string, follow bool) (*os.File, error) { return openDir(dir, follow) }

// ReadDirNames returns the names in the directory dir, in no order; dir may not be a symbolic link.
func ReadDirNames(dir string) ([]string, error) {
	f, err := openDir(dir, false)
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return names, nil
}
