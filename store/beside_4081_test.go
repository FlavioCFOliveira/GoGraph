package store_test

// No open creates a store in an absent or empty directory while the data of one stands beside it
// (rmp #4081).

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func opts4081() store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// nodes4081 opens the store in dir and returns the number of its nodes.
func nodes4081(t *testing.T, dir string) (uint64, error) {
	t.Helper()
	o, err := store.OpenCtx(t.Context(), dir, opts4081())
	if err != nil {
		return 0, err
	}
	n, err := o.Graph().Order(t.Context())
	return uint64(n), errors.Join(err, o.Close())
}

// make4081 creates a store with n nodes in dir.
func make4081(t *testing.T, dir string, n int) {
	t.Helper()
	o, err := store.OpenCtx(t.Context(), dir, opts4081())
	if err != nil {
		t.Fatal(err)
	}
	tx := o.Store().Begin()
	for i := range n {
		if err := tx.AddNode(string(rune('a' + i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tx.Commit(), o.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestNoEmptyStoreBesideTheData(t *testing.T) {
	testfw.Begin(t)
	for _, suffix := range []string{".migrating", ".v2-backup", ".restoring"} {
		for _, tc := range []struct {
			name string
			path func(t *testing.T, dir string) string // makes dir what it is, and names it
		}{
			{"absent", func(_ *testing.T, dir string) string { return dir }},
			{"empty", mkdir4081},
			{"with a trailing slash", func(_ *testing.T, dir string) string { return dir + "/" }},
			{"with a lock file only", func(t *testing.T, dir string) string {
				if err := os.WriteFile(filepath.Join(mkdir4081(t, dir), "wal.lock"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			}},
			{"relative", func(t *testing.T, dir string) string {
				t.Chdir(filepath.Dir(dir))
				return "store"
			}},
			{"the working directory", func(t *testing.T, dir string) string {
				t.Chdir(mkdir4081(t, dir))
				return "."
			}},
			{"through a link to its parent", func(t *testing.T, dir string) string {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(filepath.Dir(dir), link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "store")
			}},
			{"through a link to it", func(t *testing.T, dir string) string {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(mkdir4081(t, dir), link); err != nil {
					t.Fatal(err)
				}
				return link
			}},
		} {
			t.Run(suffix+" "+tc.name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "store")
				path := tc.path(t, dir)
				mkdir4081(t, dir+suffix)
				before, _ := os.ReadDir(dir)
				_, err := nodes4081(t, path)
				if _, ok := errors.AsType[*store.DataBesideError](err); !ok {
					t.Errorf("open = %v, want a DataBesideError", err)
				}
				if err := store.CheckFormat(path); !errors.Is(err, store.ErrDataBeside) || errors.Is(err, fs.ErrNotExist) {
					t.Errorf("CheckFormat = %v, want ErrDataBeside, and not ErrNotExist", err)
				}
				if after, _ := os.ReadDir(dir); len(after) != len(before) {
					t.Errorf("the refused open left %v", after)
				}
			})
		}
	}
}

// TestLoneLogFileIsNoOldStore: an interrupted copy that holds only the file wal is not taken for
// a store of v0.19.0. A log with a record in it is.
func TestLoneLogFileIsNoOldStore(t *testing.T) {
	testfw.Begin(t)
	whole := filepath.Join(t.TempDir(), "store")
	make4081(t, whole, 1)
	old, err := os.ReadFile(filepath.Join("wal", "testdata", "v1", "sample.wal"))
	if err != nil {
		t.Fatal(err)
	}
	stub, err := os.ReadFile(filepath.Join(whole, "wal")) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		log      []byte
		snapshot bool
		legacy   bool
	}{
		{"empty", nil, false, false},
		{"cut", stub[:20], false, false},
		{"sealed", stub, false, false},
		{"sealed, beside a snapshot", stub, true, true},
		{"an old log", old, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := mkdir4081(t, filepath.Join(t.TempDir(), "store"))
			if err := os.WriteFile(filepath.Join(dir, "wal"), tc.log, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.snapshot {
				mkdir4081(t, filepath.Join(dir, "snapshot"))
			}
			_, err := nodes4081(t, dir)
			if errors.Is(err, store.ErrLegacyFormat) != tc.legacy || errors.Is(err, store.ErrCorruption) == tc.legacy {
				t.Errorf("open = %v, want an old store %t", err, tc.legacy)
			}
			if es, _ := os.ReadDir(dir); len(es) > 2 {
				t.Errorf("the refused open left %v", es)
			}
		})
	}
}

func mkdir4081(t *testing.T, dir string) string {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestStoreOpensBesideItsBackup: a finished migration leaves its backup, and the store opens.
func TestStoreOpensBesideItsBackup(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	make4081(t, dir, 3)
	mkdir4081(t, dir+".v2-backup")
	if n, err := nodes4081(t, dir); n != 3 || err != nil {
		t.Errorf("open = %d nodes, %v, want 3", n, err)
	}
	if err := store.CheckFormat(dir); err != nil {
		t.Errorf("CheckFormat = %v", err)
	}
}

// TestRestoreStopsAnywhere does the restore of docs/persistence.md §11 up to each of its steps,
// with a store in place and without. An open then gives all the data of the old store or of the
// backup, or an error.
func TestRestoreStopsAnywhere(t *testing.T) {
	testfw.Begin(t)
	for _, had := range []bool{true, false} {
		for steps := range 5 {
			root := t.TempDir()
			dir, backup := filepath.Join(root, "store"), filepath.Join(root, "backup")
			make4081(t, backup, 5)
			if had {
				make4081(t, dir, 2)
			}
			want := uint64(2) // what an open may give before the last rename
			for i, step := range []func() error{
				func() error { // the copy is cut: a file is missing
					return errors.Join(os.CopyFS(dir+".restoring", os.DirFS(backup)), os.Remove(filepath.Join(dir+".restoring", "wal.control")))
				},
				func() error {
					return errors.Join(os.RemoveAll(dir+".restoring"), os.CopyFS(dir+".restoring", os.DirFS(backup)))
				},
				func() error {
					if !had {
						return nil
					}
					return os.Rename(dir, dir+".damaged")
				},
				func() error { want = 5; return os.Rename(dir+".restoring", dir) },
			} {
				if i >= steps {
					break
				}
				if err := step(); err != nil {
					t.Fatal(err)
				}
			}
			if !had && steps == 0 {
				continue // no store and no restore: a new store is right
			}
			n, err := nodes4081(t, dir)
			absent := !had && steps < 4 || steps == 3
			if absent && !errors.Is(err, store.ErrDataBeside) || !absent && (err != nil || n != want) {
				t.Errorf("store there before %t, stopped after step %d: open = %d nodes, %v", had, steps, n, err)
			}
		}
	}
}

// TestStoreWithALongName: a directory whose name leaves no room for the suffixes can be created.
func TestStoreWithALongName(t *testing.T) {
	testfw.Begin(t)
	for _, n := range []int{240, 250, 255} {
		dir := filepath.Join(t.TempDir(), strings.Repeat("n", n))
		if err := store.CheckFormat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%d bytes: CheckFormat = %v, want ErrNotExist", n, err)
		}
		make4081(t, dir, 1)
		if got, err := nodes4081(t, dir); got != 1 || err != nil {
			t.Errorf("%d bytes: %d nodes, %v", n, got, err)
		}
	}
}
