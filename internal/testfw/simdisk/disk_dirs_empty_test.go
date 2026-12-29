package simdisk

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDirOfEmptyDirsStays: a directory that holds only empty directories stays, with the
// others, when one of them is removed (rmp #4054).
func TestDirOfEmptyDirsStays(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	for _, p := range []string{"/s/notes/a", "/s/notes/b"} {
		if err := d.MkdirAll(p, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Remove("/s/notes/a"); err != nil {
		t.Fatal(err)
	}
	es, err := d.ReadDir("/s/notes")
	if err != nil || len(es) != 1 || es[0].Name() != "b" {
		t.Errorf("the directory holds %v, %v, want b", es, err)
	}
}
