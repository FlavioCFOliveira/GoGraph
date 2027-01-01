package paged_test

// The name of a store, and those of its data files, are durable before an open returns, also when
// somebody has changed them since the last one and synced nothing (rmp #4112).

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestMovedStoreKeepsItsCommits: a closed store is moved, or a data file of it is replaced by an
// equal one; it is opened, and a commit is acknowledged. After a power failure the store is there,
// with that commit.
func TestMovedStoreKeepsItsCommits(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	move := func(name string) func(*testing.T, *simdisk.Disk, string) string {
		return func(t *testing.T, d *simdisk.Disk, dir string) string {
			t.Helper()
			to := filepath.Join(filepath.Dir(dir), name)
			parent := filepath.Dir(to)
			if err := errors.Join(d.MkdirAll(parent, 0), d.DirSync(filepath.Dir(parent)), d.Rename(dir, to)); err != nil {
				t.Fatal(err)
			}
			return to
		}
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, d *simdisk.Disk, dir string) string
	}{
		{"renamed", move("moved")},
		{"moved to another directory", move("other/moved")},
		{"a data file replaced", func(t *testing.T, d *simdisk.Disk, dir string) string {
			t.Helper()
			replace4054(t, d, filepath.Join(dir, "pages", "nodes.bin"))
			return dir
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 12 { // which names survive is drawn from the seed of the disk
				d, dir := disk4044(t, env)
				open := func(want, next int64) {
					t.Helper()
					o, err := newLife3992(env.Fork(), 0, nil).open(ctx, d, dir)
					if err != nil {
						t.Fatal(err)
					}
					if v, err := get3992(ctx, o.Paged()); err != nil || v != want {
						t.Errorf("the store holds %d, %v, want %d", v, err, want)
					}
					if err := errors.Join(set3992(ctx, o.Paged(), next), o.CloseCtx(ctx)); err != nil {
						t.Fatal(err)
					}
				}
				open(0, 1)
				dir = tc.change(t, d, dir)
				open(1, 2)
				d.CrashHost()
				open(2, 3)
			}
		})
	}
}

// TestOpenRefusesANameThatCannotBeSynced: when the fsync of a directory that holds a name of the
// store fails, the open does too, says which directory it is, and has changed nothing.
func TestOpenRefusesANameThatCannotBeSynced(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	for _, which := range []func(dir string) string{filepath.Dir, func(dir string) string { return filepath.Join(dir, "pages") }} {
		d, dir := disk4044(t, env)
		o, err := newLife3992(env.Fork(), 0, nil).open(ctx, d, dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(set3992(ctx, o.Paged(), 1), o.CloseCtx(ctx)); err != nil {
			t.Fatal(err)
		}
		l, changes := newLife3992(env.Fork(), 0, nil), 0
		l.c.FailOnSerial(func(op faultfs.Op) error {
			switch op.Kind {
			case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose, faultfs.KindReadDir:
				return nil
			case faultfs.KindSyncDir:
				if op.Path == which(dir) {
					return errFault4044
				}
				return nil
			}
			changes++
			return nil
		})
		_, err = l.open(ctx, d, dir)
		if !errors.Is(err, store.ErrIOFailure) || !errors.Is(err, errFault4044) || !strings.Contains(err.Error(), "directory "+which(dir)+",") {
			t.Errorf("open = %v, want ErrIOFailure for %s", err, which(dir))
		}
		if changes != 0 {
			t.Errorf("the open made %d changes before it was refused", changes)
		}
	}
}

// above4112 is the operating system with an error for the fsync of some directories.
type above4112 struct {
	*pagefile.OSFS
	fail  map[string]error
	all   error    // of a sync of the whole file system
	calls []string // of these
}

func (a *above4112) SyncDir(dir string) error {
	if err := a.fail[dir]; err != nil {
		return &os.PathError{Op: "sync", Path: dir, Err: err}
	}
	return a.OSFS.SyncDir(dir)
}

func (a *above4112) SyncFileSystem(dir string) error {
	a.calls = append(a.calls, dir)
	return a.all
}

// TestOpenAndTheDirectoriesAbove: what the parent of a store is or permits does not keep the
// store from opening; a write that failed does. pages/ is the store's own, where everything does.
func TestOpenAndTheDirectoriesAbove(t *testing.T) {
	testfw.Begin(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "store")
	close3996(t, must3996(t, dir, nil))
	pages := filepath.Join(dir, pagefile.PagesDir)
	for _, tc := range []struct {
		at    string
		fails error
		all   error
		opens bool
		syncs int // of the whole file system
	}{
		{at: root, fails: syscall.EACCES, opens: true, syncs: 1},
		{at: root, fails: syscall.EPERM, opens: true, syncs: 1},
		{at: root, fails: syscall.EACCES, all: syscall.EIO, syncs: 1},
		{at: root, fails: syscall.EINVAL, opens: true},
		{at: root, fails: syscall.ENOTSUP, opens: true},
		{at: root, fails: syscall.EROFS, opens: true},
		{at: root, fails: syscall.EIO},
		{at: root, fails: syscall.ENOSPC},
		{at: pages, fails: syscall.EACCES},
		{at: pages, fails: syscall.EINVAL},
	} {
		t.Run(fmt.Sprintf("%s %v, then %v", filepath.Base(tc.at), tc.fails, tc.all), func(t *testing.T) {
			fsys := &above4112{OSFS: pagefile.NewOSFS(nil), fail: map[string]error{tc.at: tc.fails}, all: tc.all}
			o, err := open3996(dir, func(o *paged.Options) { o.FS = fsys })
			if err == nil {
				close3996(t, o)
			}
			if (err == nil) != tc.opens {
				t.Fatalf("open = %v, want success: %t", err, tc.opens)
			}
			if err != nil && (!errors.Is(err, store.ErrIOFailure) || !strings.Contains(err.Error(), "directory "+tc.at+",")) {
				t.Errorf("open = %v, want ErrIOFailure for %s", err, tc.at)
			}
			if len(fsys.calls) != tc.syncs || tc.syncs > 0 && fsys.calls[0] != dir {
				t.Errorf("the file system was synced through %v, want %d times through %s", fsys.calls, tc.syncs, dir)
			}
		})
	}
}

// TestOpenBelowClosedDirectories: a store in a directory that may only be passed, and a link to it in
// another one, open by either name, and so does a copy there. The counter says that each open came
// upon the closed directories it needs: that of the store, and for the link that one too.
func TestOpenBelowClosedDirectories(t *testing.T) {
	testfw.Begin(t)
	if os.Geteuid() == 0 {
		t.Skip("root opens every directory")
	}
	root := t.TempDir()
	home, links := filepath.Join(root, "home"), filepath.Join(root, "links")
	dir, link := filepath.Join(home, "store"), filepath.Join(links, "l")
	if err := errors.Join(os.Mkdir(home, 0o700), os.Mkdir(links, 0o700), os.Symlink(dir, link)); err != nil {
		t.Fatal(err)
	}
	close3996(t, must3996(t, dir, nil))
	if err := os.CopyFS(filepath.Join(home, "copy"), os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{home, links} {
		if err := os.Chmod(d, 0o311); err != nil { //nolint:gosec // G302: a directory, not readable for us either
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o700) }) //nolint:gosec // G302: a directory
	}
	for path, closed := range map[string]uint64{dir: 1, link: 2, filepath.Join(home, "copy"): 1} {
		be := &countingBackend{counts: map[string]uint64{}}
		metrics.SetBackend(be)
		o := must3996(t, path, nil)
		metrics.SetBackend(nil)
		if n := be.count("store.open.parent_denied"); n != closed {
			t.Errorf("%s: %d closed directories, want %d", path, n, closed)
		}
		if err := set3996(o.Paged(), 3); err != nil {
			t.Error(err)
		}
		close3996(t, o)
	}
}

// TestOpenThroughABrokenChainOfLinks: an open syncs only the first of a chain of links. When a power
// failure has taken the second one, the open fails and creates nothing (docs/persistence.md §6,
// rmp #4133); with that link made again the store is there.
func TestOpenThroughABrokenChainOfLinks(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dir, first, second := filepath.Join(root, "store"), filepath.Join(root, "first"), filepath.Join(root, "second")
	if err := errors.Join(os.Symlink(second, first), os.Symlink(dir, second)); err != nil {
		t.Fatal(err)
	}
	close3996(t, must3996(t, dir, nil))
	o := must3996(t, first, nil)
	if err := set3996(o.Paged(), 3); err != nil {
		t.Error(err)
	}
	close3996(t, o)
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if o, err := open3996(first, nil); err == nil {
		close3996(t, o)
		t.Error("a store was opened through a link that leads nowhere")
	}
	if names, err := pagefile.NewOSFS(nil).ReadDir(root); err != nil || !slices.Equal(names, []string{"first", "store"}) {
		t.Errorf("after the refused open there are %v, %v", names, err)
	}
	if err := os.Symlink(dir, second); err != nil {
		t.Fatal(err)
	}
	o = must3996(t, first, nil)
	if v, err := get3996(o.Paged()); err != nil || strings.TrimLeft(v, "0") != "3" {
		t.Errorf("the store holds %s, %v, want 3", v, err)
	}
	close3996(t, o)
}
