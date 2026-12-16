//go:build linux || darwin || freebsd || netbsd || openbsd

package migrate

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// holdLockAcrossRename reports whether the source lock may stay held while
// the source directory is renamed: a flock(2) follows the open file, not its
// name.
const holdLockAcrossRename = true

// acquireLock takes the exclusive, non-blocking flock(2) the previous
// engine's WAL writer takes on path (store/wal lock_unix.go), so a running
// store and a migration exclude each other. The lock file holds no store
// data; it is created empty when absent, as the writer creates it.
func acquireLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // G304: the lock file of the store being migrated; O_NOFOLLOW refuses a symbolic link
	if err != nil {
		return nil, fmt.Errorf("migrate: open lock file %q: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() // the lock error is the one reported
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrStoreLocked
		}
		return nil, fmt.Errorf("migrate: flock %q: %w", path, err)
	}
	return f, nil
}

// releaseLock releases the flock held by f and closes it.
func releaseLock(f *os.File) error {
	uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return errors.Join(uerr, f.Close())
}

// syncDir makes the entries of directory path durable.
func syncDir(path string) error {
	d, err := os.Open(path) //nolint:gosec // G304: a directory of the migration (the source's parent)
	if err != nil {
		return fmt.Errorf("migrate: open directory %q for fsync: %w", path, err)
	}
	serr := d.Sync()
	if cerr := d.Close(); serr == nil {
		serr = cerr
	}
	if serr != nil {
		return fmt.Errorf("migrate: fsync directory %q: %w", path, serr)
	}
	return nil
}
