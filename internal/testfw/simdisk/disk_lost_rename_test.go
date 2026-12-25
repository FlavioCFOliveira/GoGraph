package simdisk

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestLostRenameSparesTheNewName: a rename s -> a is lost in a failed fsync of the directory.
// Then the name s is made anew, by a creation or by a rename, and an fsync succeeds. s is
// durable: a power failure takes a away, and must not put what s was before over what it is now.
func TestLostRenameSparesTheNewName(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		old  bool // s was durable before the rename
		back bool // s is made anew by the rename a -> s, not by a creation
		file bool // s is a file, not a directory with one in it
	}{
		{name: "directory made again"},
		{name: "directory made again, the old one durable", old: true},
		{name: "directory renamed back", back: true},
		{name: "directory renamed back, durable before", old: true, back: true},
		{name: "file made again", file: true},
		{name: "file made again, the old one durable", file: true, old: true},
		{name: "file renamed back", file: true, back: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDisk(1, 0)
			d.SetDirSyncFaultLoses(true)
			must := func(errs ...error) {
				t.Helper()
				if err := errors.Join(errs...); err != nil {
					t.Fatal(err)
				}
			}
			must(d.MkdirAll("/d", 0), d.DirSync("/"))
			content := func(name string) string {
				if tc.file {
					return name
				}
				return name + "/f"
			}
			create := func(text string) {
				t.Helper()
				if !tc.file {
					must(d.MkdirAll("/d/s", 0))
				}
				h, err := d.OpenFile(content("/d/s"), os.O_CREATE|os.O_RDWR)
				must(err)
				_, err = h.Write([]byte(text))
				must(err, h.Sync(), h.Close())
				if !tc.file {
					must(d.DirSync("/d/s"))
				}
			}
			create("old")
			if tc.old {
				must(d.DirSync("/d"))
			}
			must(d.Rename("/d/s", "/d/a"))
			d.ArmDirSyncFaultForPath("/d")
			if err := d.DirSync("/d"); err == nil {
				t.Fatal("the armed fsync succeeded")
			}
			want := "new"
			if tc.back {
				want = "old"
				must(d.Rename("/d/a", "/d/s"))
			} else {
				create("new")
			}
			must(d.DirSync("/d"))
			d.CrashHost()
			if got, err := d.ReadFile(content("/d/s")); string(got) != want || err != nil {
				t.Errorf("after the power failure s holds %q, %v, want the synced %q", got, err, want)
			}
			if _, err := d.ReadFile(content("/d/a")); err == nil {
				t.Error("the lost name a is there after the power failure")
			}
		})
	}
}

// TestUndoneRenameGivesTheOldDirectoryOnly: a durable directory s is renamed to a, and a new s is
// made and synced inside, but its own name is not. A power failure that undoes the rename gives
// the old s back, and nothing of the new one: a store whose parent was not synced is gone.
func TestUndoneRenameGivesTheOldDirectoryOnly(t *testing.T) {
	testfw.Begin(t)
	for _, lost := range []bool{true, false} { // in a failed fsync, or never synced
		t.Run(fmt.Sprintf("lost %t", lost), func(t *testing.T) {
			d := NewDisk(1, 0)
			d.SetOutcome(OutcomeNamesSurvive, false)
			d.SetDirSyncFaultLoses(true)
			must := func(errs ...error) {
				t.Helper()
				if err := errors.Join(errs...); err != nil {
					t.Fatal(err)
				}
			}
			create := func(name string) {
				t.Helper()
				must(d.MkdirAll("/d/s/"+name+".d", 0))
				h, err := d.OpenFile("/d/s/"+name, os.O_CREATE|os.O_RDWR)
				must(err)
				_, err = h.Write([]byte(name))
				must(err, h.Sync(), h.Close(), d.DirSync("/d/s"))
			}
			must(d.MkdirAll("/d", 0), d.DirSync("/"))
			create("old")
			must(d.DirSync("/d"))
			if !lost {
				d.ArmRenameRollbackForPath("/d/a")
			}
			must(d.Rename("/d/s", "/d/a"))
			if lost {
				d.ArmDirSyncFaultForPath("/d")
				if err := d.DirSync("/d"); err == nil {
					t.Fatal("the armed fsync succeeded")
				}
			}
			create("new")
			d.CrashHost()
			es, err := d.ReadDir("/d/s")
			if err != nil || len(es) != 2 || es[0].Name() != "old" || es[1].Name() != "old.d" {
				t.Errorf("after the power failure s holds %v, %v, want old and old.d", es, err)
			}
			if es, err := d.ReadDir("/d"); err != nil || len(es) != 1 {
				t.Errorf("after the power failure the parent holds %v, %v, want s only", es, err)
			}
		})
	}
}
