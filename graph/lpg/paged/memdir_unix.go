//go:build linux || darwin || freebsd || netbsd || openbsd

package paged

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// memLocks reports whether the platform has locks that end with their process.
const memLocks = true

// errFileLocked reports a lock that another open file holds.
var errFileLocked = errors.New("paged: file is locked")

// tryLockFile takes the exclusive flock(2) of f without waiting. Closing f releases it.
func tryLockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errFileLocked
	}
	return err
}

// ownFile reports whether the user of this process owns the file info describes.
func ownFile(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(st.Uid) == int64(os.Geteuid())
}
