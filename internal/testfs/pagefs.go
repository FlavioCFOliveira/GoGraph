package testfs

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// PageFS adapts an [FS] to the store/pagefile filesystem seam
// ([pagefile.FS]), so data-file creation, page writes, syncs, renames and
// directory fsyncs run through the FS's fault rules. Files it opens are
// [*FSFile]. Every [pagefile.IOMode] is validated and then treated as
// buffered: fault injection does not model OS-cache bypass.
//
// Concurrency: safe for concurrent use, with the guarantees of the wrapped
// [FS].
type PageFS struct {
	fs *FS
}

var (
	_ pagefile.FS   = PageFS{}
	_ pagefile.File = (*FSFile)(nil)
	_ pagefile.File = (*FaultFile)(nil)
)

// NewPageFS returns a [PageFS] over fs.
func NewPageFS(fs *FS) PageFS { return PageFS{fs: fs} }

// OpenFile opens path with flag ([OpCreate] or [OpOpen]); mode must be valid.
func (p PageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	if !mode.Valid() {
		return nil, fmt.Errorf("testfs: open %q: invalid I/O mode %d", path, uint8(mode))
	}
	f, err := p.fs.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Remove deletes path ([OpRemove]).
func (p PageFS) Remove(path string) error { return p.fs.Remove(path) }

// Rename moves oldPath onto newPath ([OpRename]).
func (p PageFS) Rename(oldPath, newPath string) error { return p.fs.Rename(oldPath, newPath) }

// SyncDir fsyncs the directory dir ([OpDirSync], matched on dir).
func (p PageFS) SyncDir(dir string) error { return p.fs.DirSync(dir) }

// MkdirAll creates dir and its missing parents at mode 0o700 ([OpMkdirAll]).
func (p PageFS) MkdirAll(dir string) error { return p.fs.MkdirAll(dir) }
