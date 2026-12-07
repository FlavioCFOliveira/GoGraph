//go:build unix

package stats

import (
	"os"
	"runtime"
	"syscall"
)

// PeakRSS returns the peak resident set size, in bytes, of the exited process
// described by ps, and true. It returns false when ps is nil or carries no
// resource usage.
//
// getrusage(2) reports ru_maxrss in bytes on Darwin and in KiB on Linux and
// the BSDs; PeakRSS normalises both to bytes.
//
// PeakRSS is safe for concurrent use.
func PeakRSS(ps *os.ProcessState) (int64, bool) {
	if ps == nil {
		return 0, false
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0, false
	}
	return maxRSSBytes(int64(ru.Maxrss), runtime.GOOS), true
}

// maxRSSBytes converts a ru_maxrss value to bytes for goos.
func maxRSSBytes(maxrss int64, goos string) int64 {
	switch goos {
	case "darwin", "ios":
		return maxrss
	default:
		return maxrss * 1024
	}
}
