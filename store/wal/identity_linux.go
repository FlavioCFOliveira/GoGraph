//go:build linux

package wal

import (
	"os"

	"golang.org/x/sys/unix"
)

func osIdentity(path string) (FileIdentity, uint64, error) {
	const want = unix.STATX_INO | unix.STATX_BTIME | unix.STATX_MTIME
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, want|unix.STATX_NLINK, &st); err != nil {
		return FileIdentity{}, 0, &os.PathError{Op: "statx", Path: path, Err: err}
	}
	return FileIdentity{
		Inode:    st.Ino,
		BirthSec: st.Btime.Sec, BirthNsec: st.Btime.Nsec,
		ModSec: st.Mtime.Sec, ModNsec: st.Mtime.Nsec,
		Valid: st.Mask&want == want,
	}, uint64(st.Nlink), nil
}
