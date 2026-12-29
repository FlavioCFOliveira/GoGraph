//go:build linux

package pagefile

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// SyncFileSystem makes all that is in the file system of dir durable, names included
// (syncfs(2)). It needs no right but to read dir.
func (o *OSFS) SyncFileSystem(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: store-chosen directory, by design
	if err != nil {
		return err
	}
	err = unix.Syncfs(int(d.Fd()))
	if cerr := d.Close(); err == nil && cerr != nil {
		return cerr
	}
	if err != nil {
		return &fs.PathError{Op: "syncfs", Path: dir, Err: err}
	}
	return nil
}
