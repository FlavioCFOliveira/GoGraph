//go:build !(linux || darwin || freebsd || openbsd)

package migrate

// freeSpace reports that this platform cannot measure free space; the
// migration then skips the check and relies on the write errors.
func freeSpace(string) (free, dev uint64, known bool, err error) { return 0, 0, false, nil }
