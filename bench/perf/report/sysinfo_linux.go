//go:build linux

package report

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// statMount reports the filesystem type magic and id; Linux statfs(2) does
// not report the mount point.
func statMount(m *Mount) {
	var st unix.Statfs_t
	if err := unix.Statfs(m.Path, &st); err != nil {
		return
	}
	m.FSType = fmt.Sprintf("0x%x", st.Type)
	m.FSID = fmt.Sprintf("%x:%x", st.Fsid.Val[0], st.Fsid.Val[1])
}

// coreClasses is unknown on Linux.
func coreClasses() CoreClasses { return CoreClasses{} }

// LoadAvg returns the 1-, 5- and 15-minute load averages from /proc/loadavg,
// or nil when it cannot be read. It is safe for concurrent use.
func LoadAvg() []float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil
	}
	f := strings.Fields(string(b))
	if len(f) < 3 {
		return nil
	}
	out := make([]float64, 3)
	for i := range out {
		if out[i], err = strconv.ParseFloat(f[i], 64); err != nil {
			return nil
		}
	}
	return out
}

// cpuModel returns the processor model, as go test's "cpu:" line reads it on
// Linux (the first "model name" of /proc/cpuinfo), or "" when unavailable.
func cpuModel() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
