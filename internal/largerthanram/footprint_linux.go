//go:build linux

package largerthanram

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
)

// footprint reads VmRSS and VmHWM (kB) from /proc/self/status.
func footprint() (Memory, error) {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return Memory{}, fmt.Errorf("largerthanram: %w", err)
	}
	var m Memory
	var seen int
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := bytes.Cut(sc.Bytes(), []byte(":"))
		if !ok {
			continue
		}
		var dst *uint64
		switch string(k) {
		case "VmRSS":
			dst = &m.Current
		case "VmHWM":
			dst = &m.Peak
		default:
			continue
		}
		f := bytes.Fields(v)
		if len(f) != 2 || string(f[1]) != "kB" {
			return Memory{}, fmt.Errorf("largerthanram: /proc/self/status %s: unexpected %q", k, v)
		}
		n, err := strconv.ParseUint(string(f[0]), 10, 64)
		if err != nil || n > 1<<54 {
			return Memory{}, fmt.Errorf("largerthanram: /proc/self/status %s: %q", k, f[0])
		}
		*dst = n << 10
		seen++
	}
	if seen != 2 {
		return Memory{}, fmt.Errorf("largerthanram: /proc/self/status lacks VmRSS or VmHWM")
	}
	return m, nil
}
