package paged_test

// The first open of a copy by every kind of path, and with errors that are no failed fsync
// (rmp #4054): what does not concern the copy itself must not shut it for good.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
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
				rec := o.PagedRecovery()
				close3996(t, o)
				if i > 0 {
					if rec != nil && rec.CopyCheck != "" {
						t.Errorf("the second open takes the store for a copy: %s", rec.CopyCheck)
					}
					if !linked && !fsys.dirs[filepath.Dir(real)] {
						t.Errorf("the second open does not sync the name of the store; synced: %v", fsys.dirs)
					}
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

// TestSoundCopyOverAnInterruptedOne: the first open of a copy was interrupted, and what it noted
// stays, because the names are hidden. The same copy put into the directory again opens. One
// that may lack something is refused, and opens once the user has done what the error says.
func TestSoundCopyOverAnInterruptedOne(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	cp := copy4054(t, root)
	src := filepath.Join(root, "src")
	marks := func(dir string) (m []string) {
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			if e.Name()[0] == '.' {
				m = append(m, e.Name())
			}
		}
		return m
	}
	for _, tc := range []struct {
		at      string // the note after which the open ends
		refused bool
	}{
		{"nodes.bin.begun-", false}, {"undo.bin.done-", false}, {"nodes.bin.begun-1", true}, {"log-fffffff", true}, {"names", true},
	} {
		t.Run(tc.at, func(t *testing.T) {
			dir := cp(filepath.Join(filepath.Base(t.Name()), "copy"))
			if tc.refused { // as a kill leaves it, of a copy with another content
				note := filepath.Join(dir, pagefile.UnsyncedDir, tc.at)
				if tc.at == "log-fffffff" {
					note = filepath.Join(dir, pagefile.CopyDir, tc.at)
				}
				if err := os.MkdirAll(note, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				hit := false
				fsys := &syncedDirs{OSFS: pagefile.NewOSFS(nil), dirs: map[string]bool{}, mkdir: func(d string) error {
					if hit {
						return errors.New("the open ends here")
					}
					hit = strings.HasPrefix(filepath.Base(d), tc.at)
					return nil
				}}
				if o, err := open3996(dir, func(o *paged.Options) { o.FS = fsys }); err == nil {
					close3996(t, o)
					t.Fatal("the first open was not interrupted")
				}
			}
			if len(marks(dir)) == 0 {
				t.Fatal("the interrupted open left no note")
			}
			es, err := os.ReadDir(dir) // emptied by hand, except for the hidden names
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range es {
				if e.Name()[0] != '.' {
					if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
				t.Fatal(err)
			}
			o, err := open3996(dir, nil)
			if tc.refused {
				if !errors.Is(err, store.ErrIOFailure) || !strings.Contains(err.Error(), pagefile.UnsyncedDir) || !strings.Contains(err.Error(), pagefile.CopyDir) {
					t.Fatalf("open = %v, want a refusal that names both directories", err)
				}
				for _, m := range []string{pagefile.UnsyncedDir, pagefile.CopyDir} {
					if err := os.RemoveAll(filepath.Join(dir, m)); err != nil {
						t.Fatal(err)
					}
				}
				other := filepath.Join(filepath.Dir(dir), "other") // what is left is copied without them
				if err := os.CopyFS(other, os.DirFS(dir)); err != nil {
					t.Fatal(err)
				}
				dir = other
				o, err = open3996(dir, nil)
			}
			if err != nil {
				t.Fatalf("a sound copy: %v", err)
			}
			if err := set3996(o.Paged(), 2); err != nil {
				t.Error(err)
			}
			close3996(t, o)
			if m := marks(dir); len(m) > 0 {
				t.Errorf("the open leaves %v", m)
			}
		})
	}
	dst := filepath.Join(root, "backup")
	if err := os.MkdirAll(filepath.Join(dst, pagefile.CopyDir, "log-fffffff"), 0o700); err != nil {
		t.Fatal(err)
	}
	o := must3996(t, src, nil)
	if _, err := o.BackupDir(t.Context(), dst, store.BackupOptions{}); err != nil {
		t.Fatalf("a backup into a directory with an old mark: %v", err)
	}
	close3996(t, o)
	if m := marks(dst); len(m) > 0 {
		t.Errorf("the backup leaves %v", m)
	}
	o = must3996(t, dst, nil)
	close3996(t, o)
}
