package claimdir_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestMain(m *testing.M) { testfw.Main(m) }

func claim(dir, source string) (*claimdir.Dir, error) {
	return claimdir.Claim(pagefile.NewOSFS(nil), dir, "wal", source, true)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func TestClaimAndDiscard(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	source := filepath.Join(root, "source")
	absent, empty := filepath.Join(root, "absent"), filepath.Join(root, "empty")
	if err := errors.Join(os.Mkdir(source, 0o700), os.Mkdir(empty, 0o700)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{absent, empty} {
		d, err := claim(dir, source)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := claim(dir, source); err == nil {
			t.Errorf("%s was claimed twice", filepath.Base(dir))
		}
		w := filepath.Join(dir, "wal")
		pages := filepath.Join(dir, pagefile.PagesDir)
		if err := errors.Join(os.Mkdir(pages, 0o700), os.Mkdir(wal.SegmentDir(w), 0o700),
			os.WriteFile(filepath.Join(pages, pagefile.FileKindNodes.String()), nil, 0o600),
			os.WriteFile(wal.SegmentPath(w, 1), nil, 0o600), os.WriteFile(wal.ControlPath(w), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		if err := d.Discard(); err != nil {
			t.Error(err)
		}
		d.Release()
	}
	if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory that Claim created is still there: %v", err)
	}
	if got := names(t, empty); len(got) != 0 {
		t.Errorf("the directory that was there holds %v", got)
	}
}

func TestDiscardKeepsTheFilesOfOthers(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dir := filepath.Join(root, "d")
	d, err := claim(dir, filepath.Join(root, "source"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Release()
	if err := os.WriteFile(filepath.Join(dir, "theirs"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.Discard(); err == nil {
		t.Error("Discard does not say that the directory stays")
	}
	if got := names(t, dir); len(got) != 1 || got[0] != "theirs" {
		t.Errorf("the directory holds %v, want the file of the other one alone", got)
	}
}

// TestMarkOfAnUnfinishedCopy: the directory is marked from the claim to the end of the copy, a
// mark alone does not keep the next one out, and it stays while a file of somebody else does.
func TestMarkOfAnUnfinishedCopy(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	source, dir := filepath.Join(root, "source"), filepath.Join(root, "d")
	pages := filepath.Join(dir, pagefile.PagesDir)
	d, err := claim(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, dir); !slices.Contains(got, pagefile.CopyDir) {
		t.Errorf("the claimed directory holds %v, want the mark", got)
	}
	if err := errors.Join(os.Mkdir(pages, 0o700), os.WriteFile(filepath.Join(pages, "theirs"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := d.Discard(); err == nil {
		t.Error("Discard does not say that a file stays")
	}
	d.Release()
	if got := names(t, dir); !slices.Contains(got, pagefile.CopyDir) {
		t.Errorf("the directory holds %v: without the mark it looks like a damaged store", got)
	}
	if _, err := claim(dir, source); !errors.Is(err, claimdir.ErrTarget) {
		t.Errorf("Claim of a directory with a file of somebody else = %v, want ErrTarget", err)
	}
	if err := os.RemoveAll(pages); err != nil {
		t.Fatal(err)
	}
	if d, err = claim(dir, source); err != nil {
		t.Fatalf("Claim of a directory that holds the mark alone: %v", err)
	}
	d.Finish()
	d.Release()
	if got := names(t, dir); slices.Contains(got, pagefile.CopyDir) {
		t.Errorf("after the copy the directory holds %v", got)
	}
}

func TestRefusedTargets(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	source, full, link := filepath.Join(root, "source"), filepath.Join(root, "full"), filepath.Join(root, "link")
	if err := errors.Join(os.Mkdir(source, 0o700), os.Mkdir(full, 0o700), os.WriteFile(filepath.Join(full, "x"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	targets := []string{source, filepath.Join(source, "in"), filepath.Join(source, "deep", "in"), full}
	if err := os.Symlink(source, link); err == nil {
		targets = append(targets, filepath.Join(link, "in"))
	}
	for _, dir := range targets {
		if _, err := claim(dir, source); !errors.Is(err, claimdir.ErrTarget) {
			t.Errorf("Claim(%s) = %v, want ErrTarget", dir[len(root):], err)
		}
	}
	if d, err := claim(filepath.Join(root, "source-2"), source); err != nil {
		t.Errorf("a neighbour whose name begins with that of the store: %v", err)
	} else {
		d.Release()
	}
	if _, err := claim(filepath.Join(root, "no", "parent"), source); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a target without a parent: %v, want ErrNotExist", err)
	}
	if got := names(t, source); len(got) != 0 {
		t.Errorf("a refused claim created %v in the store", got)
	}
}
