//go:build unix

package store_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// A store directory that somebody else made (rmp #4125): it cannot keep an operation waiting, and
// cannot make it write outside the store.

const (
	segment4125 = "wal.d/0000000000000001.wal"
	// grace4125 is how long an operation may go on after the end of its context.
	grace4125 = time.Second
	// hung4125 is when the test stops waiting for it.
	hung4125 = 5 * time.Second
)

func options4125() store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// write4125 opens the store in dir, creates a node in it and closes it.
func write4125(ctx context.Context, dir string) error {
	o, err := store.OpenCtx(ctx, dir, options4125())
	if err != nil {
		return err
	}
	return errors.Join(node4125(ctx, o), o.Close())
}

func node4125(ctx context.Context, o *store.Opened[string, float64]) error {
	e := cypher.NewEngineWithOpened(o)
	res, err := e.RunInTx(ctx, "CREATE (:N {v: 1})", nil)
	if err != nil {
		return err
	}
	return res.Close()
}

// nodes4125 counts the nodes of an open store.
func nodes4125(t *testing.T, o *store.Opened[string, float64]) uint64 {
	t.Helper()
	n, err := o.Paged().Order(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// files4125 is the content of every regular file below dir and the target of every link, and the
// names of the rest.
func files4125(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = fi.Mode().Type().String()
		if fi.Mode().IsRegular() {
			out[p] = fmt.Sprint(fi.Size())
			if fi.Size() < 64<<20 { // a sparse file is not read
				b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test
				out[p] = string(b)
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func changed4125(before, after map[string]string) (names []string) {
	for p := range maps.Keys(after) {
		if b, ok := before[p]; !ok || b != after[p] {
			names = append(names, p)
		}
	}
	for p := range maps.Keys(before) {
		if _, ok := after[p]; !ok {
			names = append(names, p)
		}
	}
	slices.Sort(names)
	return names
}

// within4125 runs f with a context that ends after limit, and fails when f goes on longer than
// grace4125 after that.
func within4125(t *testing.T, limit time.Duration, f func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	done := make(chan error, 1)
	t0 := time.Now()
	go func() { done <- f(ctx) }()
	select {
	case err := <-done:
		if d := time.Since(t0); d > limit+grace4125 {
			t.Errorf("ended after %v, with a context of %v: %v", d, limit, err)
		}
		return err
	case <-time.After(limit + hung4125):
		t.Fatalf("hangs %v after the end of its context", hung4125)
		return nil
	}
}

// plant4125 changes a copy of a store. outside is a directory with a whole store of somebody else.
type plant4125 func(dir, outside string) error

func replace4125(rel string, put func(path, outside string) error) plant4125 {
	return func(dir, outside string) error {
		path := filepath.Join(dir, rel)
		return errors.Join(os.RemoveAll(path), put(path, outside))
	}
}

func fifo4125(rel string) plant4125 {
	return replace4125(rel, func(path, _ string) error { return syscall.Mkfifo(path, 0o600) })
}

func link4125(rel string) plant4125 {
	return replace4125(rel, func(path, outside string) error { return os.Symlink(filepath.Join(outside, rel), path) })
}

func dir4125(rel string) plant4125 {
	return replace4125(rel, func(path, _ string) error { return os.Mkdir(path, 0o700) })
}

func size4125(rel string, n int64) plant4125 {
	return func(dir, _ string) error { return os.Truncate(filepath.Join(dir, rel), n) }
}

func both4125(ps ...plant4125) plant4125 {
	return func(dir, outside string) error {
		for _, p := range ps {
			if err := p(dir, outside); err != nil {
				return err
			}
		}
		return nil
	}
}

// damageEnd4125 appends to the log of the store in dir what looks like a frame that was written whole
// and changed since.
func damageEnd4125(dir string) error {
	path := filepath.Join(dir, segment4125)
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, slices.Repeat([]byte{0xA5}, 4096)...), 0o600) //nolint:gosec // G703: as above
}

// foreign4125 puts the wal.control of the other store in place.
func foreign4125(dir, outside string) error {
	b, err := os.ReadFile(filepath.Join(outside, "wal.control")) //nolint:gosec // G304: a file of the test
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "wal.control"), b, 0o600) //nolint:gosec // G703: below the test's directory
}

// unsafe4125 checks that err is an UnsafeFileError that names dir/rel.
func unsafe4125(t *testing.T, err error, dir, rel string) {
	t.Helper()
	var u *store.UnsafeFileError
	if !errors.Is(err, store.ErrUnsafeFile) || !errors.As(err, &u) {
		t.Errorf("error %v, want an UnsafeFileError", err)
		return
	}
	if want := filepath.Join(dir, rel); u.Path != want || !strings.Contains(err.Error(), want) {
		t.Errorf("the error names %s, want %s: %v", u.Path, want, err)
	}
}

func TestHostileStore_4125(t *testing.T) {
	env := testfw.Begin(t)
	root := env.TempDir()
	clean, outside := filepath.Join(root, "clean"), filepath.Join(root, "outside")
	for _, dir := range []string{clean, outside} {
		if err := write4125(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}
	// What the engine may leave in a store, so that a link of that name leads somewhere.
	for _, name := range []string{"pages.tmp", ".bulk-build", ".unfinished-copy", ".unsynced-copy", ".migration-building"} {
		if err := os.Mkdir(filepath.Join(outside, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "wal.control.tmp"), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	type row struct {
		name string
		do   plant4125
		// rel is what the error names; "" for a store that is refused in another way.
		rel string
		// deep: CheckFormat, which looks at no file below, accepts it.
		deep bool
		// want is the error of an open, when it is no UnsafeFileError.
		want  error
		limit time.Duration // of the context
	}
	rows := append(make([]row, 0, 64), []row{
		{name: "both directories and the control file of another store", do: both4125(link4125("pages"), link4125("wal.d"), foreign4125)},
		{name: "a segment of 64 GiB", do: size4125(segment4125, 64<<30), deep: true, want: wal.ErrSegmentLength},
		// Shorter than the bound: the scan has to end with the context.
		{name: "a segment of 8 GiB", do: size4125(segment4125, 8<<30), deep: true, want: context.DeadlineExceeded, limit: 200 * time.Millisecond},
	}...)
	for _, rel := range []string{"wal", "wal.control", "wal.lock", "wal.control.tmp", "pages/nodes.bin", "pages/undo.bin", segment4125} {
		deep := strings.Contains(rel, "/")
		rows = append(rows,
			row{name: "pipe " + rel, do: fifo4125(rel), rel: rel, deep: deep},
			row{name: "link " + rel, do: link4125(rel), rel: rel, deep: deep},
			row{name: "directory " + rel, do: dir4125(rel), rel: rel, deep: deep})
	}
	for _, rel := range []string{"pages", "wal.d", "pages.tmp", ".bulk-build", ".unfinished-copy", ".unsynced-copy", ".migration-building"} {
		rows = append(rows, row{name: "pipe " + rel, do: fifo4125(rel), rel: rel}, row{name: "link " + rel, do: link4125(rel), rel: rel})
	}
	before := files4125(t, outside)
	for i, r := range rows {
		if r.limit == 0 {
			r.limit = 10 * time.Second
		}
		if r.rel == "" && r.want == nil {
			r.want = store.ErrUnsafeFile
		}
		for _, op := range []struct {
			name string
			run  func(ctx context.Context, dir string) error
		}{
			{"Open", write4125},
			{"CheckFormat", func(_ context.Context, dir string) error { return store.CheckFormat(dir) }},
			{"Verify", func(ctx context.Context, dir string) error {
				rep, err := check.Verify(ctx, dir, check.VerifyOptions{})
				if err == nil && !rep.OK() {
					// Damage is a finding.
					err = fmt.Errorf("%w: %v", r.want, rep.Findings)
				}
				return err
			}},
			{"Repair", func(ctx context.Context, dir string) error {
				_, err := check.Repair(ctx, dir, dir+"-repaired", check.RepairOptions{CutLog: true})
				if _, serr := os.Lstat(dir + "-repaired"); serr == nil {
					err = fmt.Errorf("a copy was made: %w", err)
				}
				return err
			}},
		} {
			t.Run(r.name+"/"+op.name, func(t *testing.T) {
				dir := filepath.Join(root, fmt.Sprintf("s%d%s", i, op.name))
				if err := os.CopyFS(dir, os.DirFS(clean)); err != nil {
					t.Fatal(err)
				}
				if err := r.do(dir, outside); err != nil {
					t.Fatal(err)
				}
				if op.name == "Repair" && strings.HasPrefix(r.rel, "pages/") {
					// It looks at the data files only of a store whose log it can cut.
					if err := damageEnd4125(dir); err != nil {
						t.Fatal(err)
					}
				}
				mine := files4125(t, dir)
				err := within4125(t, r.limit, func(ctx context.Context) error { return op.run(ctx, dir) })
				switch {
				case r.deep && op.name == "CheckFormat":
					if err != nil {
						t.Errorf("CheckFormat = %v; it does not look there", err)
					}
				case r.rel != "":
					unsafe4125(t, err, dir, r.rel)
				case !errors.Is(err, r.want):
					t.Errorf("error %v, want %v", err, r.want)
				}
				if names := changed4125(mine, files4125(t, dir)); len(names) > 0 {
					t.Errorf("the refused store was changed: %v", names)
				}
				if names := changed4125(before, files4125(t, outside)); len(names) > 0 {
					t.Fatalf("changed outside the store: %v", names)
				}
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			})
		}
	}
	t.Run("hard link of the temporary control file", func(t *testing.T) {
		dir := filepath.Join(root, "hard")
		if err := errors.Join(os.CopyFS(dir, os.DirFS(clean)), os.Link(filepath.Join(outside, "wal.control.tmp"), filepath.Join(dir, "wal.control.tmp"))); err != nil {
			t.Fatal(err)
		}
		if err := within4125(t, 10*time.Second, func(ctx context.Context) error { return write4125(ctx, dir) }); !errors.Is(err, store.ErrUnsafeFile) {
			t.Errorf("error %v, want an UnsafeFileError", err)
		}
		if names := changed4125(before, files4125(t, outside)); len(names) > 0 {
			t.Errorf("changed outside the store: %v", names)
		}
	})
	t.Run("the store path is a pipe", func(t *testing.T) {
		dir := filepath.Join(root, "pipe")
		if err := syscall.Mkfifo(dir, 0o600); err != nil {
			t.Fatal(err)
		}
		unsafe4125(t, within4125(t, time.Second, func(ctx context.Context) error { return write4125(ctx, dir) }), dir, "")
	})
	t.Run("backup target", func(t *testing.T) {
		o, err := store.Open(clean, options4125())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = o.Close() }() // checked where it matters, in the other tests
		for _, r := range []struct {
			rel string
			do  plant4125
		}{{"wal.lock", fifo4125("wal.lock")}, {"wal.lock", link4125("wal.lock")}, {"", fifo4125("")}} {
			dir := filepath.Join(root, "backup")
			// The rest of a backup that was cut: such a directory may be taken again.
			if err := errors.Join(os.MkdirAll(filepath.Join(dir, ".unfinished-copy"), 0o700), r.do(dir, outside)); err != nil {
				t.Fatal(err)
			}
			unsafe4125(t, within4125(t, 10*time.Second, func(ctx context.Context) error {
				_, err := o.BackupDir(ctx, dir, store.BackupOptions{})
				return err
			}), dir, r.rel)
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}
		if names := changed4125(before, files4125(t, outside)); len(names) > 0 {
			t.Errorf("changed outside the store: %v", names)
		}
	})
}

// TestHostileOldStore_4125: the same for a migration, which reads a store of v0.19.0.
func TestHostileOldStore_4125(t *testing.T) {
	env := testfw.Begin(t)
	root, old := env.TempDir(), filepath.Join("..", "internal", "migrate", "testdata", "legacy", "v4-tail")
	outside := filepath.Join(root, "outside")
	if err := errors.Join(os.CopyFS(outside, os.DirFS(old)), os.Mkdir(filepath.Join(outside, "snapshot.bak"), 0o700)); err != nil {
		t.Fatal(err)
	}
	type row struct {
		name string
		do   plant4125
		rel  string // "" for one that is refused in another way
		want error  // of such a one
	}
	rows := append(make([]row, 0, 32), []row{
		{"a segment of 64 GiB", size4125("wal.d/0000000000000002.wal", 64<<30), "", wal.ErrBadMagic},
		{"wal.control of 64 GiB", size4125("wal.control", 64<<30), "", wal.ErrControlCorrupt},
		// Its checksum is read to the end, as far as the context allows.
		{"csr.bin of 64 GiB", size4125("snapshot/csr.bin", 64<<30), "", context.DeadlineExceeded},
	}...)
	for _, rel := range []string{"wal", "wal.control", "wal.lock", "wal.d", segment4125, "wal.d/0000000000000002.wal", "snapshot", "snapshot.bak", "snapshot/manifest.json", "snapshot/csr.bin", "snapshot/mapper.bin"} {
		rows = append(rows, row{"pipe " + rel, fifo4125(rel), rel, nil}, row{"link " + rel, link4125(rel), rel, nil})
	}
	before := files4125(t, outside)
	for i, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			dir := filepath.Join(root, fmt.Sprintf("m%d", i))
			if err := errors.Join(os.CopyFS(dir, os.DirFS(old)), r.do(dir, outside)); err != nil {
				t.Fatal(err)
			}
			mine := files4125(t, dir)
			limit := 10 * time.Second
			if errors.Is(r.want, context.DeadlineExceeded) {
				limit = time.Second
			}
			err := within4125(t, limit, func(ctx context.Context) error {
				_, err := migrate.Migrate(ctx, migrate.Config[string, float64]{
					Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(), Dir: dir, MemoryBytes: migrate.MinMemoryBytes,
				})
				return err
			})
			if r.rel != "" {
				unsafe4125(t, err, dir, r.rel)
			} else if !errors.Is(err, r.want) {
				t.Errorf("error %v, want %v", err, r.want)
			}
			if names := changed4125(mine, files4125(t, dir)); len(names) > 0 {
				t.Errorf("the refused store was changed: %v", names)
			}
			if names := changed4125(before, files4125(t, outside)); len(names) > 0 {
				t.Errorf("changed outside the store: %v", names)
			}
			if _, err := os.Lstat(dir + ".migrating"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the staging store stays: %v", err)
			}
		})
	}
}

// TestLinkedStoreDirectory_4125: the store directory itself may be a symbolic link, and the
// directory that holds a store or a backup too. Files that nobody knows do not matter.
func TestLinkedStoreDirectory_4125(t *testing.T) {
	env := testfw.Begin(t)
	root := env.TempDir()
	disk, dir := filepath.Join(root, "disk"), filepath.Join(root, "store")
	if err := errors.Join(write4125(t.Context(), disk), os.Symlink(disk, dir), os.Symlink(root, filepath.Join(disk, "notes")), syscall.Mkfifo(filepath.Join(disk, "pipe"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, filepath.Join(disk, "notes", "store")} {
		if err := errors.Join(store.CheckFormat(d), write4125(t.Context(), d)); err != nil {
			t.Fatalf("%s: %v", d, err)
		}
	}
	o, err := store.Open(dir, options4125())
	if err != nil {
		t.Fatal(err)
	}
	backups := filepath.Join(root, "backups")
	backup := filepath.Join(backups, "backup")
	if err := errors.Join(os.Mkdir(filepath.Join(root, "other"), 0o700), os.Symlink(filepath.Join(root, "other"), backups)); err != nil {
		t.Fatal(err)
	}
	if err := write4125(t.Context(), filepath.Join(backups, "new")); err != nil {
		t.Errorf("create a store in a linked directory: %v", err)
	}
	_, err = o.BackupDir(t.Context(), backup, store.BackupOptions{})
	n := nodes4125(t, o)
	if err := errors.Join(err, o.Close()); err != nil || n != 3 {
		t.Fatalf("%d nodes, %v; want 3", n, err)
	}
	link := filepath.Join(root, "backup-link")
	if err := os.Symlink(backup, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, link} {
		if rep, err := check.Verify(t.Context(), d, check.VerifyOptions{CrossReferences: true}); err != nil || !rep.OK() {
			t.Errorf("verify %s: %v, %v", d, rep, err)
		}
	}
	if err := write4125(t.Context(), link); err != nil {
		t.Errorf("open the backup through a link: %v", err)
	}
	if err := damageEnd4125(disk); err != nil {
		t.Fatal(err)
	}
	if rep, err := check.Repair(t.Context(), dir, filepath.Join(root, "repaired"), check.RepairOptions{CutLog: true}); err != nil || !rep.Verify.OK() {
		t.Errorf("repair through a link: %v, %v", rep, err)
	}
}
