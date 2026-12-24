package testfs_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// newRuleFS returns an FS without rules, closed when the test ends.
func newRuleFS(t *testing.T) *testfs.FS {
	t.Helper()
	fsys := testfs.NewFS(testfs.FSOptions{})
	t.Cleanup(func() {
		if err := fsys.Close(); err != nil {
			t.Errorf("testfs.FS.Close: %v", err)
		}
	})
	return fsys
}

// TestPageFSConformance runs the data-file seam's conformance suite over
// PageFS with no rule armed. The FS opens without O_NOFOLLOW, so it does not
// claim Caps.Symlinks.
func TestPageFSConformance(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunPageFS(t, func(t *testing.T, env *testfw.Env) (pagefile.FS, string) {
		return testfs.NewPageFS(newRuleFS(t)), env.TempDir()
	}, fsconf.Caps{PermissionBits: true, DirFS: true})
}

// TestWALFSConformance runs the WAL seam's conformance suite over FS with no
// rule armed.
func TestWALFSConformance(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunWALFS(t, func(t *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
		return walSeam{newRuleFS(t)}, env.TempDir()
	}, fsconf.Caps{PermissionBits: true})
}

// walSeam presents an FS as the WAL seam: its OpenFile returns the
// *testfs.FSFile as a wal.WALFile.
type walSeam struct{ *testfs.FS }

func (w walSeam) OpenFile(path string, flag int) (wal.WALFile, error) {
	f, err := w.FS.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return f, nil
}
