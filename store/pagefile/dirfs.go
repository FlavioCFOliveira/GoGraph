package pagefile

import (
	"os"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
)

// DirFS is the optional directory surface of an [FS]: listing a directory and
// removing a tree. The paged bulk builder (store/bulk) requires it of an
// injected FS, and the index build's external sort (graph/lpg/paged) spills
// through an FS only when it has it. It is a separate interface so that
// existing implementations of [FS] keep compiling.
//
// Contract of implementations:
//   - ReadDir returns the entry names of dir, sorted. A missing dir yields an
//     error satisfying errors.Is(err, fs.ErrNotExist); a path naming a file
//     yields one satisfying errors.Is(err, syscall.ENOTDIR).
//   - RemoveAll removes path and everything under it; an absent path is not
//     an error (os.RemoveAll).
//
// Concurrency: implementations are safe for concurrent use by multiple
// goroutines, like [FS].
type DirFS interface {
	// ReadDir lists the entry names of dir in ascending order.
	ReadDir(dir string) ([]string, error)
	// RemoveAll removes path and any children it contains.
	RemoveAll(path string) error
}

var _ DirFS = (*OSFS)(nil)

// ReadDir lists the entry names of dir in ascending order. It fails for a symbolic link
// (syscall.ELOOP) instead of listing its target, as [OSFS.OpenFile] refuses one, and for a file
// (syscall.ENOTDIR).
func (o *OSFS) ReadDir(dir string) ([]string, error) {
	names, err := storefile.ReadDirNames(dir)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// RemoveAll removes path and any children it contains (os.RemoveAll).
func (o *OSFS) RemoveAll(path string) error { return os.RemoveAll(path) }
