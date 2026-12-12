//go:build unix

package main

import (
	"io/fs"
	"runtime"
	"syscall"
)

// allocatedBytes returns the bytes the file system allocated for a file: its
// 512-byte block count (st_blocks), or the apparent size when the platform
// does not report it.
func allocatedBytes(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Blocks >= 0 {
		return uint64(st.Blocks) * 512 //nolint:gosec // G115: guarded non-negative.
	}
	return uint64(max(info.Size(), 0)) //nolint:gosec // G115: guarded non-negative.
}

// maxRSS returns the process's peak resident set size in bytes, as getrusage
// reports it: bytes on Darwin, KiB on Linux and the BSDs.
func maxRSS() (uint64, bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil || ru.Maxrss < 0 {
		return 0, false
	}
	rss := uint64(ru.Maxrss) //nolint:gosec // G115: guarded non-negative.
	if runtime.GOOS != "darwin" && runtime.GOOS != "ios" {
		rss *= 1024
	}
	return rss, true
}
