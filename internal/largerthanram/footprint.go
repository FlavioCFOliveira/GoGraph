package largerthanram

import "errors"

// ErrFootprintUnsupported is returned by [Footprint] on a platform without a
// process-memory probe.
var ErrFootprintUnsupported = errors.New("largerthanram: process memory probe unsupported on this platform")

// Memory is one sample of the calling process's memory.
//
// Memory is a plain value and safe for concurrent use.
type Memory struct {
	// Current is the memory the process holds now, in bytes: the physical
	// footprint on Darwin (ri_phys_footprint), the resident set on Linux
	// (VmRSS).
	Current uint64
	// Peak is the largest Current over the process's lifetime, in bytes:
	// ri_lifetime_max_phys_footprint on Darwin, VmHWM on Linux.
	Peak uint64
}

// Footprint samples the calling process's memory. It returns
// [ErrFootprintUnsupported] on a platform without a probe.
//
// Footprint is safe for concurrent use.
func Footprint() (Memory, error) { return footprint() }
