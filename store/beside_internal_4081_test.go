package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// endingFS ends a migration right after somebody has looked beside the store directory.
type endingFS struct {
	pagefile.DirFS
	parent string
	end    func()
}

func (f *endingFS) ReadDir(dir string) ([]string, error) {
	names, err := f.DirFS.ReadDir(dir)
	if dir == f.parent && f.end != nil {
		f.end()
		f.end = nil
	}
	return names, err
}

// TestMigrationEndsWhileAnOpenLooks: the open sees no store, then the data beside it, and the
// migration gives the store its name in between. That is a store, not an interruption (rmp #4081).
func TestMigrationEndsWhileAnOpenLooks(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	o, err := Open(dir+".migrating", Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	p := formatProbe{data: &endingFS{DirFS: pagefile.NewOSFS(nil), parent: filepath.Dir(dir), end: func() {
		if err := os.Rename(dir+".migrating", dir); err != nil {
			t.Error(err)
		}
	}}}
	if f, _, err := inspectForOpen(dir, p); f != formatPaged || err != nil {
		t.Errorf("the open finds format %d, %v, want the store that is there now", f, err)
	}
}
