//go:build linux || darwin || freebsd || netbsd || openbsd

package wal

import (
	"fmt"
	"os"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
)

// acquireLock creates (or opens) a LOCK file at path and acquires an
// exclusive flock(2) on it in non-blocking mode. It returns the open
// file handle, which the caller must retain until [releaseLock] is
// called.
//
// flock(2) is used rather than fcntl(2) / OFD locks because:
//   - It is available on every POSIX target the module supports.
//   - Unlike advisory locks, it is released automatically by the
//     kernel when the process dies, so a crashed writer cannot
//     permanently strand the lock.
//   - LOCK_NB makes the call fail immediately rather than block,
//     so a second process sees [ErrWALLocked] without hanging.
//
// The lock file is not the WAL data file: creating a dedicated LOCK
// sentinel avoids any interaction between the flock held here and the
// O_APPEND writes the [Writer] makes to the WAL data file.
func acquireLock(path string) (*os.File, error) {
	return lockFile(path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
}

// lockForReading takes the lock at path, which must exist, shared with others that only read:
// flock(2) needs no permission to write.
func lockForReading(path string) (*os.File, error) {
	return lockFile(path, os.O_RDONLY, syscall.LOCK_SH)
}

// lockFile takes the lock how on the file at path opened with flag.
func lockFile(path string, flag, how int) (*os.File, error) {
	f, err := storefile.OpenFile(path, flag)
	if err != nil {
		return nil, fmt.Errorf("wal: open lock file %q: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, ErrWALLocked
		}
		return nil, fmt.Errorf("wal: flock %q: %w", path, err)
	}
	// The creator of a store removes the lock file with its directory when it fails.
	// A lock on the removed file would exclude nobody (rmp #3993).
	held, err := f.Stat()
	if err == nil {
		var named os.FileInfo
		if named, err = os.Lstat(path); err == nil && os.SameFile(held, named) {
			return f, nil
		}
	}
	releaseLock(f)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("wal: check lock file %q: %w", path, err)
	}
	return nil, ErrWALLocked
}

// releaseLock releases the flock held by f and closes the
// file. Both operations are best-effort: a failure here means the OS
// will release the lock when the process exits anyway.
func releaseLock(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}
