//go:build linux || darwin || freebsd || openbsd

package migrate

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// freeSpace returns the bytes available to an unprivileged writer on the
// filesystem holding path, and its device number; known is false when the
// platform cannot say.
func freeSpace(path string) (free, dev uint64, known bool, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, false, fmt.Errorf("migrate: statfs %q: %w", path, err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, false, fmt.Errorf("migrate: stat %q: %w", path, err)
	}
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false, nil
	}
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(sys.Dev), true, nil //nolint:gosec,unconvert // G115: block counts, sizes and device numbers are non-negative; the field types differ per platform
}
