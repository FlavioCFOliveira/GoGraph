package paged_test

// What a backup does to its target and to Close (rmp #3997).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// hookedFS calls back at two places of a backup.
type hookedFS struct {
	*pagefile.OSFS
	made func(dir string)        // after a directory was made in dir
	open func(path string) error // before a file is opened
}

func (h *hookedFS) MkdirAll(dir string) error {
	err := h.OSFS.MkdirAll(dir)
	if h.made != nil {
		h.made(filepath.Dir(dir))
	}
	return err
}

func (h *hookedFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	if h.open != nil {
		if err := h.open(path); err != nil {
			return nil, err
		}
	}
	return h.OSFS.OpenFile(path, flag, mode)
}

// TestBackupLeavesTheDirectoryOfAnother: the target is absent; while the backup creates
// it, another process takes it for a store of its own.
func TestBackupLeavesTheDirectoryOfAnother(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dst := filepath.Join(root, "b")
	fs := &hookedFS{OSFS: pagefile.NewOSFS(nil)}
	o := must3996(t, filepath.Join(root, "s"), func(o *paged.Options) { o.FS = fs })
	var other *wal.DirLock
	fs.made = func(dir string) {
		if _, err := os.Stat(dst); err != nil || other != nil || filepath.Clean(dir) != root {
			return
		}
		var err error
		if other, err = wal.LockDir(filepath.Join(dst, "wal")); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(dst, "theirs"), []byte("x"), 0o600); err != nil {
			t.Error(err)
		}
	}
	_, err := o.BackupDir(t.Context(), dst, store.BackupOptions{})
	if !errors.Is(err, wal.ErrWALLocked) {
		t.Errorf("backup = %v, want ErrWALLocked", err)
	}
	if other == nil {
		t.Fatal("the other process never came")
	}
	for _, n := range []string{"theirs", "wal.lock"} {
		if _, err := os.Stat(filepath.Join(dst, n)); err != nil {
			t.Errorf("the backup removed a file of another process: %v", err)
		}
	}
	other.Unlock()
	close3996(t, o)
}

// TestFailedBackupRemovesOnlyItsOwn: a file of somebody else that appears in the target
// stays, and so does a target that was there before.
func TestFailedBackupRemovesOnlyItsOwn(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dst := filepath.Join(root, "b")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	fs := &hookedFS{OSFS: pagefile.NewOSFS(nil)}
	o := must3996(t, filepath.Join(root, "s"), func(o *paged.Options) { o.FS = fs })
	fault := errors.New("no more files")
	plant := true
	fs.open = func(path string) error {
		if path != filepath.Join(dst, pagefile.PagesDir, pagefile.FileKindProps.String()) {
			return nil
		}
		if plant {
			if err := os.WriteFile(filepath.Join(dst, pagefile.PagesDir, "theirs"), nil, 0o600); err != nil {
				t.Error(err)
			}
		}
		return fault
	}
	if _, err := o.BackupDir(t.Context(), dst, store.BackupOptions{}); !errors.Is(err, fault) {
		t.Fatalf("backup = %v, want the fault", err)
	}
	if ents, err := os.ReadDir(filepath.Join(dst, pagefile.PagesDir)); err != nil || len(ents) != 1 || ents[0].Name() != "theirs" {
		t.Errorf("pages/ holds %v (%v), want the file of the other one alone", ents, err)
	}
	if err := os.RemoveAll(filepath.Join(dst, pagefile.PagesDir)); err != nil {
		t.Fatal(err)
	}
	plant = false
	if _, err := o.BackupDir(t.Context(), dst, store.BackupOptions{}); !errors.Is(err, fault) {
		t.Fatalf("backup = %v, want the fault", err)
	}
	if ents, err := os.ReadDir(dst); err != nil || len(ents) != 0 {
		t.Errorf("the target that was there holds %v (%v), want it empty", ents, err)
	}
	close3996(t, o)
}

// TestBackupIntoTheStore: a target inside the store is refused, whatever its name.
func TestBackupIntoTheStore(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dir := filepath.Join(root, "s")
	o := must3996(t, dir, nil)
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	targets := []string{filepath.Join(dir, "b"), filepath.Join(dir, pagefile.PagesDir, "b"), filepath.Join(link, "b"), filepath.Join(root, "x", "..", "s", "b")}
	if _, err := os.Stat(filepath.Join(root, "S")); err == nil {
		targets = append(targets, filepath.Join(root, "S", "b")) // the case does not matter here
	}
	for _, dst := range targets {
		if _, err := o.BackupDir(t.Context(), dst, store.BackupOptions{}); !errors.Is(err, store.ErrBackupTarget) {
			t.Errorf("backup into %s = %v, want ErrBackupTarget", strings.TrimPrefix(dst, root), err)
		}
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the refused backup created %s", strings.TrimPrefix(dst, root))
		}
	}
	close3996(t, o)
}

// TestCloseDoesNotWaitForAStuckBackup: the backup hangs in an operation of a slow
// destination. Close keeps to its limit, and the backup ends when the operation does.
func TestCloseDoesNotWaitForAStuckBackup(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dst := filepath.Join(root, "b")
	fs := &hookedFS{OSFS: pagefile.NewOSFS(nil)}
	o := must3996(t, filepath.Join(root, "s"), func(o *paged.Options) { o.FS = fs })
	stuck, goOn := make(chan struct{}), make(chan struct{})
	fs.open = func(path string) error {
		if path == filepath.Join(dst, pagefile.PagesDir, pagefile.FileKindRels.String()) {
			close(stuck)
			<-goOn
		}
		return nil
	}
	backup := make(chan error, 1)
	go func() {
		_, err := o.BackupDir(context.Background(), dst, store.BackupOptions{})
		backup <- err
	}()
	<-stuck
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- o.CloseCtx(ctx) }()
	select {
	case err := <-closed:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close = %v, want it to say that the backup has not ended", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("Close waits for the backup, long after its limit")
		close(goOn)
		_, _ = <-closed, <-backup // reported above
		return
	}
	close(goOn)
	if err := <-backup; !errors.Is(err, paged.ErrClosed) {
		t.Errorf("the backup ends with %v, want ErrClosed", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the backup left its target: %v", err)
	}
}

// TestCorruptControlFileCreatesNothing: an open that refuses a store without a lock file
// leaves it without one.
func TestCorruptControlFileCreatesNothing(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	close3996(t, must3996(t, dir, nil))
	ctl := filepath.Join(dir, "wal.control")
	b, err := os.ReadFile(ctl) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	b[30] ^= 1
	if err := errors.Join(os.WriteFile(ctl, b, 0o600), os.Remove(filepath.Join(dir, "wal.lock"))); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	if _, err := paged.Assemble(t.Context(), dir, nil); !errors.Is(err, wal.ErrControlCorrupt) {
		t.Errorf("Assemble = %v, want ErrControlCorrupt", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wal.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused open created a lock file (%v)", err)
	}
}
