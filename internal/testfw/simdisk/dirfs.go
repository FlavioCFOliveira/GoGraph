package simdisk

import "github.com/FlavioCFOliveira/GoGraph/store/pagefile"

// PageFS implements the optional directory surface of the data-file seam, so
// the paged bulk builder (store/bulk) and the index build's spill
// (graph/lpg/paged) run on the in-memory disk.
var _ pagefile.DirFS = PageFS{}

// ReadDir lists the entry names of dir, sorted ([Disk.ReadDir]): a missing
// dir yields an error wrapping fs.ErrNotExist, a file one wrapping
// syscall.ENOTDIR.
func (s PageFS) ReadDir(dir string) ([]string, error) {
	var names []string
	err := s.live(func() (err error) {
		names, err = readDirNames(s.disk, dir)
		return err
	})
	return names, err
}

// RemoveAll removes path and everything under it ([Disk.RemoveAll]); an
// absent path is not an error. The removal is durable only after a SyncDir
// of path's parent.
func (s PageFS) RemoveAll(path string) error {
	return s.live(func() error { return s.disk.RemoveAll(path) })
}
