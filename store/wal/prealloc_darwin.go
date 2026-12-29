package wal

import (
	"os"

	"golang.org/x/sys/unix"
)

// osPreallocate is [PreallocateFile] through fcntl(2) F_PREALLOCATE, all or nothing.
func osPreallocate(f *os.File, off, n int64) error {
	var ferr error
	cerr := control(f, func(fd int) {
		var st unix.Stat_t
		if ferr = unix.Fstat(fd, &st); ferr != nil {
			return
		}
		// The space is counted from what the file has allocated, not from its size.
		if n += off - st.Blocks*512; n <= 0 {
			return
		}
		store := unix.Fstore_t{Flags: unix.F_ALLOCATEALL, Posmode: unix.F_PEOFPOSMODE, Length: n}
		ferr = unix.FcntlFstore(uintptr(fd), unix.F_PREALLOCATE, &store)
	})
	if cerr != nil {
		return cerr
	}
	return os.NewSyscallError("fcntl F_PREALLOCATE", ferr)
}
