//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package migrate

import (
	"errors"
	"fmt"
	"os"
)

// holdLockAcrossRename reports whether the source lock may stay held while
// the source directory is renamed. The O_EXCL lock file of these platforms is
// removed by name, and an open handle may forbid the rename, so the lock is
// released first: the same weaker guarantee store/wal lock_other.go gives.
const holdLockAcrossRename = false

// acquireLock creates the previous engine's WAL lock file with O_EXCL, the
// best-effort exclusion store/wal uses where flock(2) is unavailable.
func acquireLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, ErrStoreLocked
		}
		return nil, fmt.Errorf("migrate: open lock file %q: %w", path, err)
	}
	return f, nil
}

// releaseLock closes and removes the O_EXCL lock file.
func releaseLock(f *os.File) error {
	name := f.Name()
	return errors.Join(f.Close(), os.Remove(name))
}

// syncDir is a no-op: these platforms offer no directory fsync through the
// os package, and store/wal makes no directory-durability claim on them
// either.
func syncDir(string) error { return nil }
