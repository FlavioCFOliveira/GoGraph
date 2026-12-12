//go:build !unix

package main

import "io/fs"

// allocatedBytes returns the apparent size of a file: this platform's
// allocated block count is not read.
func allocatedBytes(info fs.FileInfo) uint64 {
	return uint64(max(info.Size(), 0)) //nolint:gosec // G115: guarded non-negative.
}

// maxRSS reports that the peak resident set size is not measured on this
// platform.
func maxRSS() (uint64, bool) { return 0, false }
