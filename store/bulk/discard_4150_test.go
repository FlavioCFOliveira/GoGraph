package bulk_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestFailedBuildThatKeepsItsControlFile_4150: the last fsync of a build fails, and then its control
// file cannot be taken back, or that not be made durable. All files stay, and the error says so. An
// open finds the whole store, or an unfinished creation, and in no case a damaged store.
func TestFailedBuildThatKeepsItsControlFile_4150(t *testing.T) {
	fault := errors.New("injected")
	for _, c := range []struct {
		name string
		back bool // the control file can be moved back into the staging directory
	}{{"it stays", false}, {"its removal is not durable", true}} {
		t.Run(c.name, func(t *testing.T) {
			env := testfw.Begin(t)
			d, dir := seamDisk(t, env)
			in := randomSeamInput(env)
			walPath := filepath.Join(dir, "wal")
			control, staged := wal.ControlPath(walPath), wal.ControlPath(filepath.Join(dir, bulk.StagingDirName, "wal"))
			ctl := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
			published := false
			ctl.FailOnSerial(func(op faultfs.Op) error {
				switch {
				case op.Kind == faultfs.KindRename && op.Path == staged:
					published = true
				case published && op.Kind == faultfs.KindSyncDir:
					return fault
				case !c.back && (op.Kind == faultfs.KindRename || op.Kind == faultfs.KindRemove) && op.Path == control:
					return fault
				}
				return nil
			})
			_, err := bulk.Build(t.Context(), dir, in.input(), seamBuildOptions(ctl.PageFS(d.PageFS()), ctl.WALFS(d.WALFS())))
			if !published || !errors.Is(err, fault) || !strings.Contains(err.Error(), "its files stay in "+dir) {
				t.Errorf("Build = %v, published %v; want an error that says that the files stay", err, published)
			}
			for path, want := range map[string]bool{
				control: !c.back, staged: c.back, wal.SegmentDir(walPath): true,
				filepath.Join(dir, pagefile.PagesDir): true, filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindNodes.String()): true,
			} {
				if there, err := pathOnDisk(d, path); err != nil || there != want {
					t.Errorf("%s is there: %v (%v), want %v", path, there, err, want)
				}
			}
			o, err := openSeam(t.Context(), dir, d.PageFS(), d.WALFS())
			if c.back {
				if !errors.Is(err, store.ErrUncommittedStore) {
					t.Errorf("open = %v, want ErrUncommittedStore", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("open = %v, want the whole store", err)
			}
			requireCounts(t, o, in)
		})
	}
}
