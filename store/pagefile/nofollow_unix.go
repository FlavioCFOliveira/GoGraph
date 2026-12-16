//go:build linux || darwin || freebsd || netbsd || openbsd

package pagefile

import "syscall"

// noFollow is OR-ed into the open flags of every data file: O_NOFOLLOW makes
// the open fail with ELOOP when the final path component is a symlink, so a
// store directory adopted from an untrusted source cannot redirect page writes
// into an arbitrary file (CWE-59). It mirrors store/wal's walNoFollow.
const noFollow = syscall.O_NOFOLLOW
