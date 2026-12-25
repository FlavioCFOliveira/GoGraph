//go:build linux || darwin || freebsd || netbsd || openbsd

package storefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// always are the flags of every open. O_NONBLOCK keeps the open of a named pipe from waiting for
// its other end, O_NOCTTY a terminal from becoming that of the process.
const always = unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC

// openat opens name in the directory at, and says what it is. The descriptor blocks as any other.
func openat(at int, name, path string, flag int) (fd int, st unix.Stat_t, err error) {
	for {
		fd, err = unix.Openat(at, name, flag|always, 0o600)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return -1, st, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	if err = unix.Fstat(fd, &st); err == nil {
		err = unix.SetNonblock(fd, false)
	}
	if err != nil {
		_ = unix.Close(fd) // the error before is the result
		return -1, st, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return fd, st, nil
}

// modeOf returns the type bits of st.
func modeOf(st *unix.Stat_t) fs.FileMode {
	switch uint32(st.Mode) & unix.S_IFMT { //nolint:unconvert,nolintlint // the width differs between platforms
	case unix.S_IFREG:
		return 0
	case unix.S_IFDIR:
		return fs.ModeDir
	case unix.S_IFLNK:
		return fs.ModeSymlink
	case unix.S_IFIFO:
		return fs.ModeNamedPipe
	case unix.S_IFSOCK:
		return fs.ModeSocket
	case unix.S_IFCHR, unix.S_IFBLK:
		return fs.ModeDevice
	}
	return fs.ModeIrregular
}

func openFile(path string, flag int, below bool) (*os.File, error) {
	at, name := unix.AT_FDCWD, path
	if below {
		dir := filepath.Dir(path)
		dirfd, st, err := openat(at, dir, dir, unix.O_RDONLY|unix.O_NOFOLLOW)
		if err != nil {
			return nil, refusal(dir, true, err)
		}
		defer func() { _ = unix.Close(dirfd) }() // read only
		if err := Kind(dir, modeOf(&st), true); err != nil {
			return nil, err
		}
		at, name = dirfd, filepath.Base(path)
	}
	// The file is cut only once it is known to be one of the store.
	fd, st, err := openat(at, name, path, flag&^os.O_TRUNC|unix.O_NOFOLLOW)
	if err != nil {
		return nil, refusal(path, false, err)
	}
	err = Kind(path, modeOf(&st), false)
	if err == nil && flag&os.O_TRUNC != 0 {
		if n := uint64(st.Nlink); n > 1 { //nolint:unconvert,nolintlint // the width differs between platforms
			err = &Error{Path: path, Found: fmt.Sprintf("a file with %d hard links", n), Want: "a file of this store alone"}
		} else if terr := truncate(fd); terr != nil {
			err = &fs.PathError{Op: "truncate", Path: path, Err: terr}
		}
	}
	if err != nil {
		_ = unix.Close(fd) // nothing was written
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// truncate cuts the file fd to nothing.
func truncate(fd int) error {
	for {
		if err := unix.Ftruncate(fd, 0); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func openDir(dir string, follow bool) (*os.File, error) {
	flag := unix.O_RDONLY
	if !follow {
		flag |= unix.O_NOFOLLOW
	}
	fd, st, err := openat(unix.AT_FDCWD, dir, dir, flag)
	if err != nil {
		if follow {
			return nil, err
		}
		return nil, refusal(dir, true, err)
	}
	if err := Kind(dir, modeOf(&st), true); err != nil {
		_ = unix.Close(fd) // read only
		return nil, err
	}
	return os.NewFile(uintptr(fd), dir), nil
}
