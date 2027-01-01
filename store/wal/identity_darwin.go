//go:build darwin

package wal

import (
	"os"
	"syscall"
)

func osIdentity(path string) (FileIdentity, uint64, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return FileIdentity{}, 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return FileIdentity{}, 0, nil
	}
	return FileIdentity{
		Inode:    st.Ino,
		BirthSec: st.Birthtimespec.Sec, BirthNsec: uint32(st.Birthtimespec.Nsec), //nolint:gosec // G115: nanoseconds are below 1e9
		ModSec: st.Mtimespec.Sec, ModNsec: uint32(st.Mtimespec.Nsec), //nolint:gosec // G115: as above
		Valid: st.Ino != 0 && st.Birthtimespec.Sec != 0,
	}, uint64(st.Nlink), nil
}
