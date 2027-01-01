package migrate_test

// A migration that stops between its two renames leaves no store at <dir>, and the data beside
// it (rmp #4081). Whatever is started then, in any order, no empty store may take the place of
// the data, and the rerun ends with all of it.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

var opts4081 = store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}

// interrupted4081 migrates a store and undoes the second rename.
func interrupted4081(t *testing.T) (dir string, m *model, source map[string]string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "store")
	m = writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
	source = treeDigest(t, dir)
	if _, err := migrateDir(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Rename(dir, dir+migrate.StagingSuffix), migrate.MarkComplete(dir, dir+migrate.BackupSuffix)); err != nil {
		t.Fatal(err)
	}
	return dir, m, source
}

// refused4081 opens dir in every way that could create a store.
func refused4081(t *testing.T, dir string) {
	t.Helper()
	before, beforeErr := os.ReadDir(dir)
	o, err := store.OpenCtx(t.Context(), dir, opts4081)
	if err == nil {
		n, _ := o.Graph().Order(t.Context())
		t.Fatalf("the open succeeded with %d nodes; %v", n, o.Close())
	}
	var be *store.DataBesideError
	if !errors.As(err, &be) || !errors.Is(err, store.ErrDataBeside) || !strings.Contains(err.Error(), "gograph-migrate -store "+dir) {
		t.Errorf("open = %v, want a DataBesideError that names the command", err)
	}
	if err := store.CheckFormat(dir); !errors.Is(err, store.ErrDataBeside) {
		t.Errorf("CheckFormat = %v, want ErrDataBeside", err)
	}
	if err := build4081(t, dir); !errors.Is(err, bulk.ErrDataBeside) {
		t.Errorf("bulk.Build = %v, want ErrDataBeside", err)
	}
	after, afterErr := os.ReadDir(dir)
	if len(before) != len(after) || (beforeErr == nil) != (afterErr == nil) {
		t.Errorf("the refused opens changed the directory: %v, %v -> %v, %v", before, beforeErr, after, afterErr)
	}
}

// build4081 builds an empty store in dir.
func build4081(t *testing.T, dir string) error {
	t.Helper()
	_, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}},
		bulk.BuildOptions{Weight: pagefile.WeightEncoding{}, UnnamedCodecs: true})
	return err
}

func TestInterruptedPublicationThenAnything(t *testing.T) {
	t.Parallel()
	mkdir := func(t *testing.T, dir string) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name     string
		made     func(t *testing.T, dir string) // what somebody makes at dir after the interruption
		inTheWay bool
	}{
		{name: "nothing"},
		{name: "an empty directory", made: mkdir},
		{name: "a paged store", inTheWay: true, made: func(t *testing.T, dir string) { // as before #4081
			other := filepath.Join(t.TempDir(), "empty")
			o, err := store.OpenCtx(t.Context(), other, opts4081)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(o.Close(), os.Rename(other, dir)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a store of v0.19.0", inTheWay: true, made: func(t *testing.T, dir string) {
			writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
		}},
		{name: "a file of somebody", inTheWay: true, made: func(t *testing.T, dir string) {
			mkdir(t, dir)
			if err := os.WriteFile(filepath.Join(dir, "note"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, m, source := interrupted4081(t)
			refused4081(t, dir)
			if tc.made != nil {
				tc.made(t, dir)
			}
			if tc.inTheWay {
				staged, made := treeDigest(t, dir+migrate.StagingSuffix), treeDigest(t, dir)
				if _, err := migrateDir(t.Context(), dir); !errors.Is(err, migrate.ErrStoreInTheWay) || errors.Is(err, migrate.ErrAlreadyMigrated) {
					t.Fatalf("rerun = %v, want ErrStoreInTheWay", err)
				}
				assertSameTree(t, "staging store", dir+migrate.StagingSuffix, staged)
				assertSameTree(t, "store in the way", dir, made)
				if err := os.Rename(dir, dir+".aside"); err != nil { // as the error says
					t.Fatal(err)
				}
			}
			refused4081(t, dir)
			rep, err := migrateDir(t.Context(), dir)
			if err != nil || !rep.Resumed {
				t.Fatalf("rerun = %+v, %v, want a completed publication", rep, err)
			}
			assertAbsent(t, dir+migrate.StagingSuffix)
			assertSameTree(t, "backup", dir+migrate.BackupSuffix, source)
			assertMigrated(t, dir, m, false) // it opens beside its backup
			if _, err := migrateDir(t.Context(), dir); !errors.Is(err, migrate.ErrAlreadyMigrated) {
				t.Errorf("one more run = %v, want ErrAlreadyMigrated", err)
			}
		})
	}
}

// TestStagingStoreBesideEmptyDirectoryStays: without the backup, a run beside an empty directory
// must not delete the staging store, which may be all that is left.
func TestStagingStoreBesideEmptyDirectoryStays(t *testing.T) {
	t.Parallel()
	dir, _, _ := interrupted4081(t)
	staged := treeDigest(t, dir+migrate.StagingSuffix)
	if err := errors.Join(os.Rename(dir+migrate.BackupSuffix, dir+".elsewhere"), os.Mkdir(dir, 0o700)); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateDir(t.Context(), dir); !errors.Is(err, migrate.ErrInconsistentLayout) {
		t.Errorf("rerun = %v, want ErrInconsistentLayout", err)
	}
	assertSameTree(t, "staging store", dir+migrate.StagingSuffix, staged)
	if _, err := store.OpenCtx(t.Context(), dir, opts4081); !errors.Is(err, store.ErrDataBeside) {
		t.Errorf("open = %v, want ErrDataBeside", err)
	}
}

// TestOpenWhileAMigrationRuns: a program tries to open the store all the time while the migration
// runs. It gets an error or the whole store, never an empty one.
func TestOpenWhileAMigrationRuns(t *testing.T) {
	t.Parallel()
	for range 10 { // each look of the open can meet each step of the migration
		openWhileMigrating(t)
	}
}

func openWhileMigrating(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	m := writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	opened := make(chan error, 1)
	go func() {
		for {
			o, err := store.OpenCtx(ctx, dir, opts4081)
			switch {
			case err == nil:
				n, oerr := o.Graph().Order(ctx)
				if oerr == nil && n == 0 {
					oerr = errors.New("the open gave an empty store")
				}
				opened <- errors.Join(oerr, o.Close())
				return
			case ctx.Err() != nil:
				opened <- ctx.Err()
				return
			case errors.Is(err, store.ErrLegacyFormat), errors.Is(err, store.ErrDataBeside), errors.Is(err, wal.ErrWALLocked), errors.Is(err, store.ErrMigrationUnfinished):
			default:
				opened <- err
				return
			}
		}
	}()
	for {
		_, err := migrateDir(t.Context(), dir)
		if errors.Is(err, migrate.ErrStoreLocked) {
			continue // the open looks at the directory under its lock
		}
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	assertMigrated(t, dir, m, false)
}

// TestRemainderOfACopyIsNotMigrated: a directory with only the file wal, empty, cut or sealed,
// became an empty store with a report of success when the file was empty.
func TestRemainderOfACopyIsNotMigrated(t *testing.T) {
	t.Parallel()
	whole := filepath.Join(t.TempDir(), "store")
	o, err := store.OpenCtx(t.Context(), whole, opts4081)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	stub, err := os.ReadFile(filepath.Join(whole, "wal")) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	for _, log := range [][]byte{nil, stub[:20], stub} {
		dir := filepath.Join(t.TempDir(), "store")
		if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, "wal"), log, 0o600)); err != nil { //nolint:gosec // G703: a directory of the test
			t.Fatal(err)
		}
		want := migrate.ErrSourceIncomplete
		if len(log) == len(stub) {
			want = wal.ErrMissingControl // as before
		}
		if _, err := migrateDir(t.Context(), dir); !errors.Is(err, want) {
			t.Errorf("a log of %d bytes: Migrate = %v, want %v", len(log), err, want)
		}
		assertAbsent(t, dir+migrate.BackupSuffix)
	}
}

// TestIncompleteStagingStoreIsNotPublished: the original was renamed by hand while a migration
// was not finished. A rerun must not take what it had built so far for the store: the end of the
// old log can be missing in it.
func TestIncompleteStagingStoreIsNotPublished(t *testing.T) {
	t.Parallel()
	dir, _, _ := interrupted4081(t)
	of, err := migrate.PrintOf(dir + migrate.BackupSuffix)
	if err != nil {
		t.Fatal(err)
	}
	staging := dir + migrate.StagingSuffix
	if err := os.Rename(filepath.Join(staging, ".migration-complete-"+of), filepath.Join(staging, ".migration-building")); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateDir(t.Context(), dir); !errors.Is(err, migrate.ErrInconsistentLayout) {
		t.Errorf("rerun = %v, want ErrInconsistentLayout", err)
	}
	assertAbsent(t, dir)
}

// TestStatesOfThePublication goes through the states of doc.go: what is at <dir>, at
// <dir>.migrating and at <dir>.v2-backup, and what a run does then.
func TestStatesOfThePublication(t *testing.T) {
	t.Parallel()
	const (
		none      = "none"
		empty     = "empty"
		building  = "building"  // a staging store without the end of the log
		complete  = "complete"  // one that was made from the original
		stale     = "stale"     // one that was made from another state of the original
		published = "published" // a complete one with the other mark
		used      = "used"      // a paged store without a mark
		original  = "original"
		other     = "other" // another old store, or the original after a change
	)
	base := t.TempDir()
	old := filepath.Join(base, original)
	if err := errors.Join(os.Mkdir(old, 0o700), os.WriteFile(filepath.Join(old, "wal"), []byte("log"), 0o600)); err != nil {
		t.Fatal(err)
	}
	fill := func(t *testing.T, path, what string) {
		t.Helper()
		mark := func(name string) error { return os.MkdirAll(filepath.Join(path, name), 0o700) }
		var err error
		switch what {
		case none:
		case empty:
			err = os.Mkdir(path, 0o700)
		case original:
			copyTree(t, old, path)
			fi, serr := os.Stat(filepath.Join(old, "wal"))
			if serr != nil {
				t.Fatal(serr)
			}
			err = os.Chtimes(filepath.Join(path, "wal"), fi.ModTime(), fi.ModTime())
		case other:
			err = errors.Join(os.Mkdir(path, 0o700), os.WriteFile(filepath.Join(path, "wal"), []byte("longer log"), 0o600))
		case used:
			err = mark("pages")
		case building:
			err = errors.Join(mark("pages"), mark(".migration-building"))
		case stale:
			err = errors.Join(mark("pages"), mark(".migration-complete-0123456789abcdef"))
		case complete, published:
			err = mark("pages")
			if err == nil {
				of, perr := migrate.PrintOf(old)
				err = errors.Join(perr, mark(".migration-"+what+"-"+of))
			}
		}
		if err != nil {
			t.Fatalf("%s at %s: %v", what, path, err)
		}
	}
	inTheWay, unfit := migrate.ErrStoreInTheWay, migrate.ErrInconsistentLayout
	for _, tc := range []struct {
		at, staging, backup string
		do                  string
		err                 error
	}{
		{original, none, none, "start", nil},
		{original, building, none, "start", nil},
		{original, empty, none, "start", nil},
		{original, none, original, "", migrate.ErrBackupExists},
		{original, building, original, "", migrate.ErrBackupExists}, // the auditor's case: a copy under the tool's name
		{original, complete, none, "both renames", nil},
		{original, published, none, "both renames", nil},
		{original, complete, original, "", migrate.ErrBackupExists},
		{original, stale, none, "", inTheWay},
		{other, complete, none, "", inTheWay},     // the old program went on
		{other, complete, original, "", inTheWay}, // and the operator made a copy before
		{original, used, none, "", inTheWay},      // it can hold commits: never deleted
		{original, other, none, "", inTheWay},
		{none, complete, original, "last rename", nil},
		{empty, complete, original, "last rename", nil},
		{none, published, original, "last rename", nil},
		{none, published, none, "last rename", nil},
		{none, complete, other, "", unfit},
		{none, stale, original, "", unfit},
		{none, complete, none, "", unfit},
		{none, building, original, "", unfit},
		{none, building, none, "", migrate.ErrNotFound},
		{none, used, original, "", unfit},
		{none, used, none, "", unfit},
		{none, none, original, "", unfit},
		{none, none, none, "", migrate.ErrNotFound},
		{used, none, original, "", migrate.ErrAlreadyMigrated},
		{used, none, none, "", migrate.ErrAlreadyMigrated},
		{used, complete, original, "", inTheWay},
		{complete, none, original, "renew", nil},
		{complete, none, none, "renew", nil},
		{complete, none, other, "", unfit}, // renamed by hand, after more commits of the old program
		{published, none, other, "", unfit},
		{none, published, other, "", unfit},
		{published, none, none, "renew", nil},
		{complete, building, original, "renew", nil},
		{complete, used, original, "", inTheWay},
		{building, none, original, "", unfit},
	} {
		t.Run(tc.at+", "+tc.staging+", "+tc.backup, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			fill(t, dir, tc.at)
			fill(t, dir+migrate.StagingSuffix, tc.staging)
			fill(t, dir+migrate.BackupSuffix, tc.backup)
			do, err := migrate.Plan(dir)
			if tc.err == nil && (err != nil || do != tc.do) || tc.err != nil && !errors.Is(err, tc.err) {
				t.Errorf("a run does %q, %v; want %q, %v", do, err, tc.do, tc.err)
			}
			if err != nil && strings.Contains(err.Error(), "delete it") {
				t.Errorf("the advice deletes something: %v", err)
			}
			for _, d := range []string{tc.at, tc.staging} {
				if d == building || d == complete || d == published || d == stale {
					if _, err := store.OpenCtx(t.Context(), map[bool]string{true: dir, false: dir + migrate.StagingSuffix}[d == tc.at], opts4081); !errors.Is(err, store.ErrMigrationUnfinished) {
						t.Errorf("open of the %s store = %v, want ErrMigrationUnfinished", d, err)
					}
				}
			}
		})
	}
}
