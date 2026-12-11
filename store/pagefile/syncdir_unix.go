//go:build linux || darwin || freebsd || netbsd || openbsd

package pagefile

import "os"

// syncDir opens the directory dir read-only and fsyncs it, making the entries
// created, renamed or removed in it durable (POSIX does not make a directory
// entry durable through the file's own fsync). Errors from the open, the sync
// or the close are returned unchanged. It follows store/wal's parentDirFsync.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: store-chosen directory, by design
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
