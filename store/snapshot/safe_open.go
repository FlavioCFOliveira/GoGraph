package snapshot

import (
	"os"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
)

// openSnapshotComponent opens a component file of a snapshot for reading: csr.bin, labels.bin,
// manifest.json, an indexes/<name>.bin and so on. A snapshot can come from an untrusted source, so
// the open waits for nothing, and refuses, with an error that wraps storefile.ErrUnsafe, a
// component that is no regular file: a symbolic link, which could lead to any file that this
// process can read, a named pipe, a device. The directory of the component may not be a symbolic
// link either.
//
// The returned file is owned by the caller, who must Close it. Errors are returned verbatim.
func openSnapshotComponent(path string) (*os.File, error) {
	return storefile.OpenBelow(path, os.O_RDONLY)
}
