//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package pagefile

// syncDir is a no-op on platforms without a directory-fsync primitive
// (Windows): directory entries become durable through the file system's
// metadata journal. It mirrors store/wal's parentDirFsync fallback and gives
// no durability guarantee of its own.
func syncDir(_ string) error { return nil }
