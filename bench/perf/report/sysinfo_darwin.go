//go:build darwin

package report

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"
)

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func statMount(m *Mount) {
	var st unix.Statfs_t
	if err := unix.Statfs(m.Path, &st); err != nil {
		return
	}
	m.MountPoint = cstr(st.Mntonname[:])
	m.FSType = cstr(st.Fstypename[:])
	m.FSID = fmt.Sprintf("%x:%x", st.Fsid.Val[0], st.Fsid.Val[1])
}

// coreClasses reads the performance/efficiency split with sysctl(3), the
// keys bench/contention reads through sysctl(8).
func coreClasses() CoreClasses {
	p, err0 := unix.SysctlUint32("hw.perflevel0.logicalcpu")
	e, err1 := unix.SysctlUint32("hw.perflevel1.logicalcpu")
	if err0 != nil || err1 != nil {
		return CoreClasses{}
	}
	return CoreClasses{Performance: int(p), Efficiency: int(e)}
}

// LoadAvg returns the 1-, 5- and 15-minute load averages, or nil where the
// platform does not report them. On darwin it decodes vm.loadavg: struct
// loadavg { fixpt_t ldavg[3]; long fscale; } (sys/sysctl.h), 32-bit
// fixed-point values then a 64-bit scale after padding. It is safe for
// concurrent use.
func LoadAvg() []float64 {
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

// cpuModel returns the processor model, as go test's "cpu:" line reads it on
// darwin (sysctl machdep.cpu.brand_string), or "" when unavailable.
func cpuModel() string {
	s, err := unix.Sysctl("machdep.cpu.brand_string")
	if err != nil {
		return ""
	}
	return s
}
