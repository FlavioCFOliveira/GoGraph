//go:build unix

package pagefile

import (
	"io/fs"
	"syscall"
)

// linksOf returns the number of hard links in fi, and 1 when fi does not tell.
func linksOf(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink) //nolint:unconvert,nolintlint // the width differs between platforms
	}
	return 1
}
