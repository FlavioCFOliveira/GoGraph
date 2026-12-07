//go:build darwin

package sample

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// loadAvg decodes vm.loadavg: struct loadavg { fixpt_t ldavg[3]; long fscale; }
// (sys/sysctl.h), as bench/perf/report does for the run header.
func loadAvg() []float64 {
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(b) < 24 {
		return nil
	}
	scale := float64(binary.LittleEndian.Uint64(b[16:24]))
	if scale == 0 {
		return nil
	}
	out := make([]float64, 3)
	for i := range out {
		out[i] = float64(binary.LittleEndian.Uint32(b[4*i:])) / scale
	}
	return out
}
