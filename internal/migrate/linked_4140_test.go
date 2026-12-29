package migrate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestResumeThroughALink_4140: a migration that ended between its two renames leaves a link to the
// store that leads nowhere. A second run through that link completes it.
func TestResumeThroughALink_4140(t *testing.T) {
	env := testfw.Begin(t)
	root := env.TempDir()
	dir, link := filepath.Join(root, "store"), filepath.Join(root, "link")
	if err := errors.Join(os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "legacy", "v4-tail"))), os.Symlink("store", link)); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	cfg := Config[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(), Dir: link, MemoryBytes: MinMemoryBytes,
	}
	if _, err := Migrate(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	of, err := printOf(dir + BackupSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Rename(dir, dir+StagingSuffix), os.Mkdir(filepath.Join(dir+StagingSuffix, markComplete+of), 0o700)); err != nil {
		t.Fatal(err)
	}
	rep, err := Migrate(t.Context(), cfg)
	if err != nil || !rep.Resumed {
		t.Fatalf("the second run: %+v, %v", rep, err)
	}
	if s := kind(dir).stage; s != stageStore {
		t.Errorf("the directory holds stage %d, want a store", s)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link is gone: %v", err)
	}
}
