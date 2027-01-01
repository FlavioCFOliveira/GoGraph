package wal

import (
	"os"

	"golang.org/x/sys/unix"
)

// osPreallocate is [PreallocateFile] through fallocate(2) with FALLOC_FL_KEEP_SIZE.
func osPreallocate(f *os.File, off, n int64) error {
	var err error
	if cerr := control(f, func(fd int) {
		for {
			if err = unix.Fallocate(fd, unix.FALLOC_FL_KEEP_SIZE, off, n); err != unix.EINTR { //nolint:errorlint // a bare errno
				return
			}
		}
	}); cerr != nil {
		return cerr
	}
	if err != nil {
		// A failed call may keep a part of the space beyond the end of the file, which can lie
		// anywhere in the range: the log is filled with zeros ahead of off.
		if st, serr := f.Stat(); serr == nil && st.Size() < off+n {
			_ = f.Truncate(st.Size()) // best effort: it only gives space back
		}
		return os.NewSyscallError("fallocate", err)
	}
	return nil
}
