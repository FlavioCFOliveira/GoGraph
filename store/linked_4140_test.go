//go:build unix

package store_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestLinkedDirectories_4140: whatever makes a store in a directory that the user names, or replaces
// the store there, takes a symbolic link to the directory, and a chain of links, and the link stays.
func TestLinkedDirectories_4140(t *testing.T) {
	testfw.Begin(t)
	// Each names the directory real, which exists and is empty.
	links := map[string]func(t *testing.T, root, real string) string{
		"a link": func(t *testing.T, root, real string) string {
			return symlink4140(t, real, filepath.Join(root, "link"))
		},
		"a chain of links": func(t *testing.T, root, real string) string {
			last := symlink4140(t, real, filepath.Join(root, "last"))
			return symlink4140(t, symlink4140(t, last, filepath.Join(root, "middle")), filepath.Join(root, "link"))
		},
		"a relative link": func(t *testing.T, root, real string) string {
			rel, err := filepath.Rel(root, real)
			if err != nil {
				t.Fatal(err)
			}
			return symlink4140(t, rel, filepath.Join(root, "link")) + "/"
		},
		"a linked parent": func(t *testing.T, root, real string) string {
			return filepath.Join(symlink4140(t, filepath.Dir(real), filepath.Join(root, "link")), filepath.Base(real))
		},
	}
	for name, link := range links {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, root := t.Context(), env.TempDir()
			// place returns a link of the kind, and the directory behind it.
			place := func(name string) (named, real string) {
				real = filepath.Join(root, "disk", name)
				at := filepath.Join(root, "named-"+name)
				if err := errors.Join(os.MkdirAll(real, 0o700), os.Mkdir(at, 0o700)); err != nil {
					t.Fatal(err)
				}
				return link(t, at, real), real
			}
			healthy := func(what, dir string) {
				t.Helper()
				rep, err := check.Verify(ctx, dir, check.VerifyOptions{CrossReferences: true})
				if err != nil || !rep.OK() {
					t.Errorf("%s: verify %s: %v, %v", what, dir, rep, err)
				}
			}

			dir, real := place("store")
			for range 2 { // a creation, and an open of what it made
				if err := write4125(ctx, dir); err != nil {
					t.Fatalf("open %s: %v", dir, err)
				}
			}
			if err := errors.Join(store.CheckFormat(dir), store.CheckFormat(real)); err != nil {
				t.Error(err)
			}
			healthy("create", dir)

			backup, realBackup := place("backup")
			o, err := store.Open(dir, options4125())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := o.BackupDir(ctx, backup, store.BackupOptions{}); err != nil {
				t.Errorf("backup: %v", err)
			}
			if n := nodes4125(t, o); n != 2 {
				t.Errorf("%d nodes, want 2", n)
			}
			if err := o.Close(); err != nil {
				t.Fatal(err)
			}

			// Restore, as docs/persistence.md says, beside the directory itself. Half-way there the
			// link leads nowhere, and an open says what stands beside the place it leads to.
			if err := errors.Join(os.CopyFS(real+".restoring", os.DirFS(realBackup)), os.Rename(real, real+".damaged")); err != nil {
				t.Fatal(err)
			}
			if err := write4125(ctx, dir); !errors.Is(err, store.ErrDataBeside) || !strings.Contains(err.Error(), "store.restoring") {
				t.Errorf("open in the middle of a restore = %v, want ErrDataBeside", err)
			}
			if err := os.Rename(real+".restoring", real); err != nil {
				t.Fatal(err)
			}
			if err := write4125(ctx, dir); err != nil {
				t.Errorf("open the restored store: %v", err)
			}
			healthy("restore", dir)

			if err := damageEnd4125(real); err != nil {
				t.Fatal(err)
			}
			repaired, _ := place("repaired")
			if rep, err := check.Repair(ctx, dir, repaired, check.RepairOptions{CutLog: true}); err != nil || !rep.Verify.OK() {
				t.Errorf("repair: %v, %v", rep, err)
			}

			old, realOld := place("old")
			if err := os.CopyFS(realOld, os.DirFS(filepath.Join("..", "internal", "migrate", "testdata", "legacy", "v4-tail"))); err != nil {
				t.Fatal(err)
			}
			rep, err := migrate.Migrate(ctx, migrate.Config[string, float64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(), Dir: old, MemoryBytes: migrate.MinMemoryBytes,
			})
			if err != nil {
				t.Fatalf("migrate: %v", err)
			}
			if _, err := os.Stat(realOld + ".v2-backup"); err != nil {
				t.Errorf("the original is not beside the store: %v (report %+v)", err, rep)
			}
			if err := write4125(ctx, old); err != nil {
				t.Errorf("open the migrated store: %v", err)
			}
		})
	}
}

// symlink4140 makes the link at path, to to, and returns path.
func symlink4140(t *testing.T, to, path string) string {
	t.Helper()
	if err := os.Symlink(to, path); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestNoStoreThere_4140: no store is made through a link that leads nowhere, nor in the root of a
// file system, and the error says so.
func TestNoStoreThere_4140(t *testing.T) {
	env := testfw.Begin(t)
	root := env.TempDir()
	missing, volume := filepath.Join(root, "missing"), filepath.Join(root, "volume")
	link := symlink4140(t, missing, filepath.Join(root, "link"))
	if err := os.MkdirAll(filepath.Join(volume, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	o, err := store.Open(filepath.Join(root, "source"), options4125())
	if err != nil {
		t.Fatal(err)
	}
	for dir, says := range map[string]string{link: "leads to no directory", volume: "it is the root of a file system"} {
		if err := write4125(t.Context(), dir); !errors.Is(err, bulk.ErrTargetNotEmpty) || !strings.Contains(err.Error(), says) {
			t.Errorf("open %s = %v, want ErrTargetNotEmpty and %q", dir, err, says)
		}
		if _, err := o.BackupDir(t.Context(), dir, store.BackupOptions{}); !errors.Is(err, store.ErrBackupTarget) || !strings.Contains(err.Error(), says) {
			t.Errorf("backup into %s = %v, want ErrBackupTarget and %q", dir, err, says)
		}
		if err := store.CheckFormat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("CheckFormat(%s) = %v, want fs.ErrNotExist", dir, err)
		}
	}
	if err := o.Close(); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("something was made where the link leads: %v", err)
	}
	if ents, err := os.ReadDir(volume); err != nil || len(ents) != 1 {
		t.Errorf("the root of the file system holds %v, %v", ents, err)
	}
}

// TestCheckFormatAtOnce_4140: looks at a store of the old format do not report the lock that another
// look holds, and still report that of a program that has the store open.
func TestCheckFormatAtOnce_4140(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "old")
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "internal", "migrate", "testdata", "legacy", "v4-tail"))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wal.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				if err := store.CheckFormat(dir); !errors.Is(err, store.ErrLegacyFormat) {
					t.Errorf("CheckFormat = %v, want ErrLegacyFormat", err)
					return
				}
			}
		})
	}
	wg.Wait()
	l, err := wal.LockDir(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Unlock()
	if err := store.CheckFormat(dir); !errors.Is(err, wal.ErrWALLocked) {
		t.Errorf("CheckFormat of a store that is open = %v, want ErrWALLocked", err)
	}
}
