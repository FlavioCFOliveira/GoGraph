package claimdir_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestFollow_4140 follows links to their end, whether there is something or not.
func TestFollow_4140(t *testing.T) {
	env := testfw.Begin(t)
	root, err := filepath.EvalSymlinks(env.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(name string) string { return filepath.Join(root, name) }
	if err := errors.Join(os.Mkdir(at("dir"), 0o700), os.Symlink("dir", at("link")), os.Symlink(at("link"), at("chain")),
		os.Symlink("chain-to-nothing", at("dangling")), os.Symlink(at("nothing"), at("chain-to-nothing")),
		os.Symlink("loop", at("loop"))); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	for name, want := range map[string]string{
		"dir": "dir", "nothing": "nothing", "link": "dir", "chain": "dir", "dangling": "nothing", "loop": "loop",
	} {
		fails := name == "dangling" || name == "loop"
		if got, err := claimdir.Follow(at(name)); got != at(want) || (err != nil) != fails {
			t.Errorf("Follow(%s) = %s, %v, want %s", name, got, err, want)
		}
	}
	if _, err := claimdir.Follow(at("dangling")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Follow of a link to nothing = %v, want fs.ErrNotExist", err)
	}
	t.Chdir(root)
	if got, err := claimdir.Follow("dir"); got != "dir" || err != nil {
		t.Errorf("Follow of a relative path that is no link = %s, %v", got, err)
	}
}

// keepsControl is a file system that cannot remove a control file.
type keepsControl struct{ *pagefile.OSFS }

var errKept = errors.New("cannot remove it")

func (f keepsControl) Remove(path string) error {
	if filepath.Base(path) == filepath.Base(wal.ControlPath("wal")) {
		return errKept
	}
	return f.OSFS.Remove(path)
}

// TestDiscardStopsAtTheControlFile_4140: when the control file cannot be removed, everything it
// speaks of stays beside it, and the mark of the unfinished copy too.
func TestDiscardStopsAtTheControlFile_4140(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "copy")
	d, err := claimdir.Claim(keepsControl{pagefile.NewOSFS(nil)}, dir, "wal", "/source", true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Release()
	w := filepath.Join(dir, "wal")
	files := []string{
		wal.ControlPath(w), wal.SegmentPath(w, 1), filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindNodes.String()),
	}
	for _, f := range files {
		if err := errors.Join(os.MkdirAll(filepath.Dir(f), 0o700), os.WriteFile(f, []byte("x"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Discard(); !errors.Is(err, errKept) {
		t.Errorf("Discard = %v, want the error of the removal", err)
	}
	for _, f := range append(files, filepath.Join(dir, pagefile.CopyDir)) {
		if _, err := os.Lstat(f); err != nil {
			t.Errorf("Discard has removed it: %v", err)
		}
	}
}
