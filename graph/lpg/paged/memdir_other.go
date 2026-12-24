//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package paged

import (
	"errors"
	"io/fs"
	"os"
)

// memLocks is false: without a lock that ends with its process, nothing proves that the
// owner of an in-memory directory is gone.
const memLocks = false

var errFileLocked = errors.New("paged: file is locked")

func tryLockFile(*os.File) error { return errors.ErrUnsupported }

func ownFile(fs.FileInfo) bool { return false }
