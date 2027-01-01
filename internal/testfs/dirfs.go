package testfs

import (
	"os"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// PageFS implements the optional directory surface of the data-file seam, so
// the paged bulk builder (store/bulk) and the index build's spill
// (graph/lpg/paged) run through the FS's fault rules.
var _ pagefile.DirFS = PageFS{}

// ReadDir lists the entry names of dir, sorted ([FS.ReadDir], [OpReadDir]).
func (p PageFS) ReadDir(dir string) ([]string, error) { return p.fs.ReadDir(dir) }

// RemoveAll removes path and everything under it ([FS.RemoveAll]).
func (p PageFS) RemoveAll(path string) error { return p.fs.RemoveAll(path) }

// RemoveAll removes path and everything under it, as os.RemoveAll does
// ([OpRemove], matched on path).
func (fs *FS) RemoveAll(path string) error {
	return fs.do(Op{Kind: OpRemove, Path: path}, func() error { return os.RemoveAll(path) })
}
