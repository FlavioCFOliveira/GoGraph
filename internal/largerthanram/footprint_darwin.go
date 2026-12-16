//go:build darwin

package largerthanram

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// Darwin's proc_pid_rusage(pid, flavor, buffer) is the libproc wrapper of
// __proc_info(PROC_INFO_CALL_PIDRUSAGE, pid, flavor, 0, buffer, 0), the
// proc_info system call (number 336, golang.org/x/sys/unix SYS_PROC_INFO).
// The module has no cgo, so the call is issued directly; its result was
// checked against /usr/bin/footprint (task 3486, DECISION 5583).
const (
	sysProcInfo           = 336 // SYS_PROC_INFO
	procInfoCallPIDRusage = 9   // PROC_INFO_CALL_PIDRUSAGE
	rusageInfoV4          = 4   // RUSAGE_INFO_V4, <sys/resource.h>
)

// rusageInfo mirrors struct rusage_info_v4 of the macOS SDK's
// <sys/resource.h>: a 16-byte uuid followed by 35 uint64 counters, of which
// the probe reads two.
type rusageInfo struct {
	uuid     [16]byte
	counters [35]uint64
}

// Indexes into rusageInfo.counters (field order of rusage_info_v4).
const (
	riPhysFootprint            = 7  // ri_phys_footprint
	riLifetimeMaxPhysFootprint = 28 // ri_lifetime_max_phys_footprint
)

func footprint() (Memory, error) {
	var ri rusageInfo
	// The kernel writes at most sizeof(struct rusage_info_v4) bytes into ri,
	// which is exactly that size; no Go pointer is stored through the
	// address.
	_, _, errno := syscall.Syscall6(sysProcInfo, procInfoCallPIDRusage, uintptr(os.Getpid()), rusageInfoV4, 0,
		uintptr(unsafe.Pointer(&ri)), 0) //nolint:gosec // G103: the kernel fills a plain struct sized to rusage_info_v4; no Go pointer is stored.
	if errno != 0 {
		return Memory{}, fmt.Errorf("largerthanram: proc_pid_rusage: %w", errno)
	}
	_ = ri.uuid // layout only
	return Memory{Current: ri.counters[riPhysFootprint], Peak: ri.counters[riLifetimeMaxPhysFootprint]}, nil
}
