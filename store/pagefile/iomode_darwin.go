//go:build darwin

package pagefile

import (
	"fmt"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"
)

// DefaultIOMode is the platform default for data files: NoCache on Darwin
// (3384 DECISION 4206: buffered I/O doubles OS-cache occupancy outside the
// bounded page cache).
const DefaultIOMode = NoCache

// applyIOMode sets F_NOCACHE on f for NoCache and DirectIO (Darwin has no
// O_DIRECT; F_NOCACHE is its cache-bypass primitive). Buffered leaves f
// unchanged. A failure is returned: the caller closes f.
func applyIOMode(f *os.File, mode IOMode, _ *slog.Logger) error {
	if mode == Buffered {
		return nil
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("set F_NOCACHE: %w", err)
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) {
		_, ferr = unix.FcntlInt(fd, unix.F_NOCACHE, 1)
	}); err != nil {
		return fmt.Errorf("set F_NOCACHE: %w", err)
	}
	if ferr != nil {
		return fmt.Errorf("set F_NOCACHE: %w", ferr)
	}
	return nil
}
