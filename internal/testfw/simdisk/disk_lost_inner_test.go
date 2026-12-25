package simdisk

import (
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// inner is a disk with the durable directory /d/s and the durable directory /d/s/m1 in it.
func inner(t *testing.T, seed uint64) (d *Disk, must func(...error), in func(string) []string) {
	t.Helper()
	d = NewDisk(seed, 0)
	d.SetDirSyncFaultLoses(true)
	must = func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	in = func(dir string) (names []string) {
		es, _ := d.ReadDir(dir)
		for _, e := range es {
			names = append(names, e.Name())
		}
		return names
	}
	must(d.MkdirAll("/d/s/m1", 0), d.DirSync("/"), d.DirSync("/d"), d.DirSync("/d/s"))
	return d, must, in
}

// TestRenameInARenamedDirectory: m1 -> m2 in s, then s -> r; nothing is synced. A power failure
// keeps a part of it, but never neither of the two names, in whichever directory they are then.
func TestRenameInARenamedDirectory(t *testing.T) {
	testfw.Begin(t)
	seen := map[string]bool{}
	for seed := range uint64(64) {
		d, must, in := inner(t, seed)
		must(d.Rename("/d/s/m1", "/d/s/m2"), d.Rename("/d/s", "/d/r"))
		d.CrashHost()
		at := in("/d")
		if len(at) != 1 {
			t.Fatalf("seed %d: /d holds %v", seed, at)
		}
		names := in("/d/" + at[0])
		if len(names) != 1 {
			t.Fatalf("seed %d: %s holds %v, want m1 or m2", seed, at[0], names)
		}
		seen[at[0]+names[0]] = true
	}
	// s with m1 is possible too; the disk never gives it (Disk.pinDirentUndosLocked).
	if !seen["sm2"] || !seen["rm2"] {
		t.Errorf("seen %v, want m2 in both directories", seen)
	}
}

// TestLostRenameFollowsItsDirectory: m1 -> m2 in s is lost in a failed fsync of s. Then s is
// renamed, and that is synced. A power failure brings m1 back, in the renamed directory.
func TestLostRenameFollowsItsDirectory(t *testing.T) {
	testfw.Begin(t)
	d, must, in := inner(t, 1)
	must(d.Rename("/d/s/m1", "/d/s/m2"))
	d.ArmDirSyncFaultForPath("/d/s")
	if err := d.DirSync("/d/s"); err == nil {
		t.Fatal("the armed fsync succeeded")
	}
	must(d.Rename("/d/s", "/d/r"), d.DirSync("/d"), d.DirSync("/d/r"))
	d.CrashHost()
	if got := in("/d/r"); !slices.Equal(got, []string{"m1"}) {
		t.Errorf("r holds %v, want m1: its rename was lost, and no later fsync writes it", got)
	}
}

// TestLostRemovalMadeAnew: the same loss. m1 is made and removed once more, m2 is renamed to m3,
// and an fsync succeeds: every name has changed since, so all of them are as they are now.
func TestLostRemovalMadeAnew(t *testing.T) {
	testfw.Begin(t)
	d, must, in := inner(t, 1)
	must(d.Rename("/d/s/m1", "/d/s/m2"))
	d.ArmDirSyncFaultForPath("/d/s")
	if err := d.DirSync("/d/s"); err == nil {
		t.Fatal("the armed fsync succeeded")
	}
	must(d.MkdirAll("/d/s/m1", 0), d.Remove("/d/s/m1"), d.Rename("/d/s/m2", "/d/s/m3"), d.DirSync("/d/s"))
	d.CrashHost()
	if got := in("/d/s"); !slices.Equal(got, []string{"m3"}) {
		t.Errorf("s holds %v, want m3", got)
	}
}
