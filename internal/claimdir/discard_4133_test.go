package claimdir_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestDiscardStopsWhenItsFsyncFails: the control file is removed, and the fsync of that fails and
// loses the removal. Then all other files stay (rmp #4133): after a power failure the control file is
// back, and beside it everything that it speaks of. Without a power failure, another call
// removes the rest.
func TestDiscardStopsWhenItsFsyncFails(t *testing.T) {
	env := testfw.Begin(t)
	const dir = "/r/copy"
	w := filepath.Join(dir, "wal")
	page, segment := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindNodes.String()), wal.SegmentPath(w, 1)
	for _, crash := range []bool{false, true} {
		disk := simdisk.NewDisk(env.Rand().Uint64(), 0)
		if err := errors.Join(disk.MkdirAll("/r", 0), disk.DirSync("/")); err != nil {
			t.Fatal(err)
		}
		d, err := claimdir.Claim(disk.PageFS(), dir, "wal", "/source", false)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{page, segment, wal.ControlPath(w)} {
			if err := disk.MkdirAll(filepath.Dir(p), 0); err != nil {
				t.Fatal(err)
			}
			f, err := disk.OpenFile(p, os.O_CREATE|os.O_RDWR)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(f.Sync(), f.Close(), disk.DirSync(filepath.Dir(p)), disk.DirSync(dir)); err != nil {
				t.Fatal(err)
			}
		}
		disk.SetDirSyncFaultLoses(true)
		disk.ArmDirSyncFaultForPath(dir)
		if err := d.Discard(); !errors.Is(err, simdisk.ErrFault) {
			t.Errorf("Discard = %v, want the error of its fsync", err)
		}
		if crash {
			disk.CrashHost()
		}
		names, err := disk.PageFS().ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !disk.Exists(page) || !disk.Exists(segment) || !slices.Contains(names, pagefile.CopyDir) || disk.Exists(wal.ControlPath(w)) != crash {
			t.Errorf("crash %t: the directory holds %v; a page file %t, a segment %t", crash, names, disk.Exists(page), disk.Exists(segment))
		}
		if crash {
			continue
		}
		if err := d.Discard(); err != nil {
			t.Errorf("the second Discard = %v", err)
		}
		if names, err := disk.PageFS().ReadDir("/r"); err != nil || len(names) != 0 {
			t.Errorf("the second Discard leaves %v, %v", names, err)
		}
	}
}
