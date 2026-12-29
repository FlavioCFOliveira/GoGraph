package claimdir

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

var errSync = errors.New("the fsync of the parent fails")

// parentFails is the operating system, on which the first fsyncs of dir fail.
type parentFails struct {
	*pagefile.OSFS
	dir  string
	left int
}

func (p *parentFails) SyncDir(dir string) error {
	if dir == p.dir && p.left > 0 {
		p.left--
		return errSync
	}
	return p.OSFS.SyncDir(dir)
}

func names(t *testing.T, dir string) (n []string) {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		n = append(n, e.Name())
	}
	return n
}

// TestClaimAfterFailedParentSync: on the operating system, with the lock held, a claim whose
// parent fsync fails leaves nothing. A marked directory of a dead process gets its name anew,
// keeps its inode, and keeps its mark when that fails.
func TestClaimAfterFailedParentSync(t *testing.T) {
	env := testfw.Begin(t)
	parent := env.TempDir()
	dir, src := filepath.Join(parent, "copy"), filepath.Join(env.TempDir(), "src")
	fsys := &parentFails{OSFS: pagefile.NewOSFS(nil), dir: parent, left: 1}
	before := len(names(t, parent))
	if _, err := Claim(fsys, dir, "wal", src, true); !errors.Is(err, errSync) {
		t.Fatalf("claim = %v, want the error of the fsync", err)
	}
	if n := names(t, parent); len(n) != before {
		t.Fatalf("the failed claim leaves %v", n)
	}
	d, err := Claim(fsys, dir, "wal", src, true)
	if err != nil {
		t.Fatal(err)
	}
	d.Release() // the process dies: the mark stays
	was, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	fsys.left = 1
	if _, err := Claim(fsys, dir, "wal", src, true); !errors.Is(err, errSync) {
		t.Fatalf("claim of the marked directory = %v, want the error of the fsync", err)
	}
	if _, err := os.Stat(filepath.Join(dir, pagefile.CopyDir)); err != nil {
		t.Fatalf("the mark is gone although the name may be lost: %v", err)
	}
	if d, err = Claim(fsys, dir, "wal", src, true); err != nil {
		t.Fatal(err)
	}
	defer d.Release()
	if is, err := os.Stat(dir); err != nil || !os.SameFile(was, is) {
		t.Errorf("the directory is another one: %v", err)
	}
	if n := names(t, parent); len(n) != before+1 {
		t.Errorf("remains beside the directory: %v", n)
	}
}

// TestRealDir: the parent of the real path holds the name of the directory, however it is
// written.
func TestRealDir(t *testing.T) {
	env := testfw.Begin(t)
	root, err := filepath.EvalSymlinks(env.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "a", "store")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link, up := filepath.Join(root, "link"), filepath.Join(root, "up")
	if err := errors.Join(os.Symlink(dir, link), os.Symlink(filepath.Dir(dir), up)); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for given, want := range map[string]string{
		".": dir, "./": dir, "../store": dir, dir + "/": dir, link: dir, link + "/": dir, filepath.Join(up, "store"): dir,
		filepath.Join(up, "new"): filepath.Join(root, "a", "new"), "new": filepath.Join(dir, "new"), // not there yet
		"/no such place/x/": "/no such place/x",
	} {
		if got := RealDir(given); got != want {
			t.Errorf("RealDir(%q) = %q, want %q", given, got, want)
		}
	}
}
