//go:build linux

package pagefile

import (
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"os"

	"golang.org/x/sys/unix"
)

// DefaultIOMode is the platform default for data files: Buffered on Linux.
// DirectIO is opt-in because its alignment and cost are unverified on Linux
// (3384 DECISION 4206, sprint decision D33).
const DefaultIOMode = Buffered

// errDIOAlignUnavailable reports that statx did not return STATX_DIOALIGN
// (kernel before 6.1, or a file system that does not support direct I/O).
var errDIOAlignUnavailable = errors.New("statx reports no direct-I/O alignment")

// applyIOMode enables O_DIRECT on f for DirectIO when the file system's
// statx(STATX_DIOALIGN) alignment divides the units the page cache uses: the
// offset alignment must divide PageSize, and the memory alignment must be a
// power of two no larger than min(OS page size, PageSize), the alignment every
// page-cache frame has. Otherwise f stays buffered and the fall back is logged
// (3384 DECISION 4206: alignment is never hard-coded). Buffered and NoCache
// leave f unchanged; Linux has no F_NOCACHE. It never returns an error for a
// DirectIO fall back, only for a failure to reach the descriptor.
//
// UNVERIFIED (D33): compiled and vetted for GOOS=linux, never executed.
func applyIOMode(f *os.File, mode IOMode, logger *slog.Logger) error {
	if mode != DirectIO {
		return nil
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("enable O_DIRECT: %w", err)
	}
	var (
		dioErr        error
		offAl, memAl  uint32
		directEnabled bool
	)
	if err := rc.Control(func(fd uintptr) {
		var st unix.Statx_t
		if serr := unix.Statx(int(fd), "", unix.AT_EMPTY_PATH, unix.STATX_DIOALIGN, &st); serr != nil {
			dioErr = fmt.Errorf("statx: %w", serr)
			return
		}
		if st.Mask&unix.STATX_DIOALIGN == 0 || st.Dio_offset_align == 0 || st.Dio_mem_align == 0 {
			dioErr = errDIOAlignUnavailable
			return
		}
		offAl, memAl = st.Dio_offset_align, st.Dio_mem_align
		memLimit := uint32(min(os.Getpagesize(), PageSize)) //nolint:gosec // G115: bounded above by PageSize (16384) and positive, so it fits uint32.
		if StampBlockBytes%offAl != 0 || bits.OnesCount32(memAl) != 1 || memAl > memLimit {
			dioErr = fmt.Errorf("direct-I/O alignment (offset %d, memory %d) does not fit stamp blocks of %d and frame alignment %d",
				offAl, memAl, StampBlockBytes, memLimit)
			return
		}
		flags, gerr := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if gerr != nil {
			dioErr = fmt.Errorf("fcntl(F_GETFL): %w", gerr)
			return
		}
		if _, serr := unix.FcntlInt(fd, unix.F_SETFL, flags|unix.O_DIRECT); serr != nil {
			dioErr = fmt.Errorf("fcntl(F_SETFL, O_DIRECT): %w", serr)
			return
		}
		directEnabled = true
	}); err != nil {
		return fmt.Errorf("enable O_DIRECT: %w", err)
	}
	if !directEnabled {
		logger.Warn("pagefile: DirectIO unavailable; data file falls back to buffered I/O",
			slog.String("path", f.Name()), slog.Any("reason", dioErr))
		return nil
	}
	logger.Debug("pagefile: DirectIO enabled",
		slog.String("path", f.Name()), slog.Uint64("dio_offset_align", uint64(offAl)), slog.Uint64("dio_mem_align", uint64(memAl)))
	return nil
}
