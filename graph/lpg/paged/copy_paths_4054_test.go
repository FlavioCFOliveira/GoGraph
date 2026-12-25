package paged_test

// The first open of a copy by every kind of path, and with errors that are no failed fsync
// (rmp #4054): what does not concern the copy itself must not shut it for good.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// copy4054 makes a closed store with the value 1 below root and returns a function that copies
// it to a directory below root.
func copy4054(t *testing.T, root string) func(name string) string {
	t.Helper()
	src := filepath.Join(root, "src")
	o := must3996(t, src, nil)
	if err := set3996(o.Paged(), 1); err != nil {
		t.Fatal(err)
	}
	close3996(t, o)
	return func(name string) string {
		dst := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
			t.Fatal(err)
		}
		return dst
	}
}

// syncedDirs is the operating system; it notes the directories that are synced.
type syncedDirs struct {
	*pagefile.OSFS
	dirs  map[string]bool
	mkdir func(dir string) error
}

func (s *syncedDirs) SyncDir(dir string) error {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		s.dirs[real] = true
	}
	return s.OSFS.SyncDir(dir)
}

func (s *syncedDirs) MkdirAll(dir string) error {
	if s.mkdir != nil {
		if err := s.mkdir(dir); err != nil {
			return err
		}
	}
	return s.OSFS.MkdirAll(dir)
}

func TestCopyByAnyPath(t *testing.T) {
	testfw.Begin(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cp := copy4054(t, root)
	link := func(to, name string) string {
		l := filepath.Join(root, name)
		if err := os.Symlink(to, l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	for _, tc := range []struct {
		name string
		path func() (real, open, cwd string)
	}{
		{"absolute", func() (string, string, string) { d := cp("a/copy"); return d, d, "" }},
		{"trailing slash", func() (string, string, string) { d := cp("b/copy"); return d, d + "/", "" }},
		{"link to the store", func() (string, string, string) { d := cp("c/copy"); return d, link(d, "lc"), "" }},
		{"link to the store, slash", func() (string, string, string) { d := cp("d/copy"); return d, link(d, "ld") + "/", "" }},
		{"link to the parent", func() (string, string, string) {
			d := cp("e/copy")
			return d, filepath.Join(link(filepath.Dir(d), "le"), "copy"), ""
		}},
		{"relative", func() (string, string, string) { d := cp("f/copy"); return d, "copy", filepath.Dir(d) }},
		{"relative with dots", func() (string, string, string) { d := cp("g/copy"); return d, "../g/./copy", filepath.Dir(d) }},
		{"current directory", func() (string, string, string) { d := cp("h/copy"); return d, ".", d }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			real, open, cwd := tc.path()
			fi, err := os.Lstat(filepath.Clean(open))
			linked := err == nil && fi.Mode()&fs.ModeSymlink != 0
			if cwd != "" {
				t.Chdir(cwd)
			}
			fsys := &syncedDirs{OSFS: pagefile.NewOSFS(nil), dirs: map[string]bool{}}
			for i := range 2 {
				o, err := open3996(open, func(o *paged.Options) {
					if !linked { // a file system of the caller follows no link
						o.FS = fsys
					}
				})
				if err != nil {
					t.Fatalf("open %d: %v", i+1, err)
				}
				if err := set3996(o.Paged(), 2+i); err != nil {
					t.Error(err)
				}
				close3996(t, o)
				if i > 0 {
					break
				}
				for _, d := range []string{filepath.Join(real, "pages"), filepath.Join(real, "wal.d"), real, filepath.Dir(real)} {
					if !linked && !fsys.dirs[d] {
						t.Errorf("%s was not synced; synced: %v", d, fsys.dirs)
					}
				}
				es, err := os.ReadDir(real)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range es {
					if e.Name()[0] == '.' {
						t.Errorf("the open leaves %s", e.Name())
					}
				}
				clear(fsys.dirs)
			}
			if fsys.dirs[filepath.Dir(real)] {
				t.Error("the second open takes the store for a copy, or for one that is not finished")
			}
		})
	}
}

// TestCopyAfterAnErrorThatIsNoFsync: the first open fails for another reason. It works once the
// reason has gone.
func TestCopyAfterAnErrorThatIsNoFsync(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	cp := copy4054(t, root)
	chmod := func(path string, to, back fs.FileMode) (func(), func()) {
		set := func(m fs.FileMode) func() {
			return func() {
				if err := os.Chmod(path, m); err != nil {
					t.Fatal(err)
				}
			}
		}
		return set(to), set(back)
	}
	full := ""
	for _, tc := range []struct {
		name string
		make func(dir string) (spoil, repair func())
	}{
		{"parent that cannot be read", func(dir string) (func(), func()) { return chmod(filepath.Dir(dir), 0o311, 0o700) }},
		{"read-only segment", func(dir string) (func(), func()) {
			return chmod(filepath.Join(dir, "wal.d", "0000000000000001.wal"), 0o400, 0o600)
		}},
		{"read-only marker", func(dir string) (func(), func()) { return chmod(filepath.Join(dir, "wal"), 0o400, 0o600) }},
		{"no room for the state", func(string) (func(), func()) {
			return func() { full = "nodes.bin.begun-" }, func() { full = "" }
		}},
		{"no room for the names", func(string) (func(), func()) { return func() { full = "names" }, func() { full = "" } }},
		{"no room for the last mark", func(string) (func(), func()) {
			return func() { full = pagefile.CopyDir }, func() { full = "" }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getuid() == 0 {
				t.Skip("root may do everything") // an environment without the condition
			}
			dir := cp(filepath.Join(filepath.Base(t.Name()), "copy"))
			spoil, repair := tc.make(dir)
			spoil()
			fsys := &syncedDirs{OSFS: pagefile.NewOSFS(nil), dirs: map[string]bool{}, mkdir: func(d string) error {
				if b := filepath.Base(d); full != "" && (b == full || len(b) > len(full) && b[:len(full)] == full) {
					return &fs.PathError{Op: "mkdir", Path: d, Err: syscall.ENOSPC}
				}
				return nil
			}}
			with := func(o *paged.Options) { o.FS = fsys }
			o, err := open3996(dir, with)
			if err == nil {
				t.Log("the open does not need it")
				close3996(t, o)
			} else {
				t.Logf("%v", err)
				if full != "" && !errors.Is(err, syscall.ENOSPC) {
					t.Errorf("the error does not name the full disk: %v", err)
				}
			}
			repair()
			if o, err = open3996(dir, with); err != nil {
				t.Fatalf("open once the reason has gone: %v", err)
			}
			if err := set3996(o.Paged(), 2); err != nil {
				t.Error(err)
			}
			close3996(t, o)
		})
	}
}
