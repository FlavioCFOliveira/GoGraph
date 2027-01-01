package claimdir

import (
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// kinds are the names in a store directory, of this format and of the one before, that the engine
// opens or writes below. true stands for a directory.
var kinds = map[string]bool{
	pagefile.PagesDir: true, pagefile.PagesTmpDir: true, pagefile.StagingDir: true,
	pagefile.CopyDir: true, pagefile.UnsyncedDir: true, filepath.Base(wal.SegmentDir("wal")): true,
	"snapshot": true, "snapshot.bak": true,
	"wal": false, "wal.tmp": false, filepath.Base(wal.LockPath("wal")): false,
	filepath.Base(wal.ControlPath("wal")): false, filepath.Base(wal.ControlPath("wal")) + ".tmp": false,
}

// CheckKinds returns the names in the store directory dir, which may be a symbolic link. It fails
// with a [*storefile.Error] when a name of the store stands for something of another kind, a
// symbolic link or a named pipe for example. It opens nothing but dir. Files of others are not
// judged: the engine does not touch them.
//
// The opens that follow check what they get again. This look comes before anything is written, and
// covers the directories in which the engine makes and removes names.
func CheckKinds(dir string) ([]string, error) {
	f, err := storefile.OpenDir(dir, true)
	if err != nil {
		return nil, err
	}
	ents, err := f.ReadDir(-1)
	_ = f.Close() // read only
	if err != nil {
		return nil, err
	}
	names := make([]string, len(ents))
	for i, e := range ents {
		names[i] = e.Name()
		isDir, ours := kinds[names[i]]
		if strings.HasPrefix(names[i], pagefile.MigrationMark) {
			isDir, ours = true, true
		}
		if ours {
			if err := storefile.Kind(filepath.Join(dir, names[i]), e.Type(), isDir); err != nil {
				return nil, err
			}
		}
	}
	return names, nil
}
