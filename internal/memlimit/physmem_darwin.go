//go:build darwin

package memlimit

import (
	"math"

	"golang.org/x/sys/unix"
)

// physicalMemory returns the installed RAM in bytes (sysctl hw.memsize).
func physicalMemory() (int64, bool) {
	n, err := unix.SysctlUint64("hw.memsize")
	if err != nil || n == 0 {
		return 0, false
	}
	return int64(min(n, math.MaxInt64)), true
}
