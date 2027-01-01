//go:build linux

package memlimit

import (
	"math"

	"golang.org/x/sys/unix"
)

// physicalMemory returns the installed RAM in bytes (sysinfo(2): totalram
// in units of mem_unit bytes).
func physicalMemory() (int64, bool) {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err != nil {
		return 0, false
	}
	total, unit := uint64(si.Totalram), uint64(si.Unit)
	if unit == 0 {
		unit = 1 // kernels before 2.3.23 leave mem_unit 0, meaning bytes
	}
	if total == 0 {
		return 0, false
	}
	if total > math.MaxInt64/unit {
		return math.MaxInt64, true
	}
	return int64(total * unit), true
}
