package migrate_test

// Round-trip tests of the migration (task 3487): a store written by the
// previous engine, with a v3 or v4 WAL tail, migrates to a paged store that
// holds the same graph and schema; the source survives untouched as the
// backup; a corrupted snapshot component aborts with a typed error.
//
// Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// assertAbsent fails when path exists.
func assertAbsent(t testing.TB, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s exists after the migration (stat: %v)", path, err)
	}
}

func TestMigrateRoundTrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		kind  legacyKind
		dense bool
		// needsOld: the tail needs the previous engine's recovery, which the
		// migration no longer embeds (D641): it is refused and the source kept.
		needsOld bool
	}{
		{kind: legacyKind{name: "v4 tail", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true}},
		{kind: legacyKind{name: "v3 tail", slug: "v3-tail", frameVersion: 3, snapshot: true, tail: true}},
		{kind: legacyKind{name: "snapshot only", slug: "snapshot-only", frameVersion: 4, snapshot: true}, dense: true},
		// The base history creates a constraint: without a snapshot it is part
		// of the tail, which only the previous engine's recovery could replay.
		{kind: legacyKind{name: "WAL only", slug: "wal-only", frameVersion: 4, tail: true}, needsOld: true},
		{kind: legacyKind{name: "tail changes constraints", slug: "tail-changes-constraints", frameVersion: 4, snapshot: true, tail: true, tailConstraint: true}, needsOld: true},
	}
	for _, tc := range cases {
		t.Run(tc.kind.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "store")
			m := writeLegacy(t, dir, tc.kind)
			source := treeDigest(t, dir)

			rep, err := migrateDir(ctx, dir)
			if tc.needsOld {
				if !errors.Is(err, migrate.ErrTailNeedsOldRecovery) {
					t.Fatalf("Migrate = %v, want ErrTailNeedsOldRecovery", err)
				}
				assertSameTree(t, "refused source", dir, source)
				return
			}
			if err != nil {
				t.Fatalf("Migrate: %v", err)
			}
			if rep.Resumed {
				t.Fatal("report: resumed, want a full migration")
			}
			if tc.kind.tail && rep.TailTxns == 0 {
				t.Fatal("report: no tail transaction replayed")
			}
			if !tc.kind.tail && rep.TailTxns != 0 {
				t.Fatalf("report: %d tail transactions without a tail", rep.TailTxns)
			}
			if rep.SplitRels == 0 && tc.kind.snapshot {
				t.Fatal("report: the multi-typed relationship was not reported split")
			}
			backup := dir + migrate.BackupSuffix
			if rep.BackupDir != backup {
				t.Fatalf("report: backup %q, want %q", rep.BackupDir, backup)
			}
			assertSameTree(t, "backup", backup, source)
			assertAbsent(t, dir+migrate.StagingSuffix)
			assertAbsent(t, dir+migrate.ScratchSuffix)
			assertMigrated(t, dir, m, tc.dense)

			// The paged open refuses the old format, naming the tool, and
			// changes nothing.
			_, err = store.OpenPagedCtx(ctx, backup, store.Options[string, float64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
			}, pagedOptions())
			if !errors.Is(err, store.ErrLegacyFormat) || !strings.Contains(err.Error(), "cmd/gograph-migrate") {
				t.Fatalf("OpenPaged(backup) = %v, want ErrLegacyFormat naming cmd/gograph-migrate", err)
			}
			assertSameTree(t, "backup after the refused open", backup, source)

			// A second run finds the migrated store.
			if _, err := migrateDir(ctx, dir); !errors.Is(err, migrate.ErrAlreadyMigrated) {
				t.Fatalf("second Migrate = %v, want ErrAlreadyMigrated", err)
			}
		})
	}
}

// TestMigrateCompletesInterruptedPublication covers a crash between the two
// renames of the publication: <dir>.v2-backup and <dir>.migrating without
// <dir>. A rerun completes it.
func TestMigrateCompletesInterruptedPublication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "store")
	m := writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
	source := treeDigest(t, dir)
	if _, err := migrateDir(ctx, dir); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := errors.Join(os.Rename(dir, dir+migrate.StagingSuffix), migrate.MarkComplete(dir, dir+migrate.BackupSuffix)); err != nil {
		t.Fatal(err)
	}
	rep, err := migrateDir(ctx, dir)
	if err != nil || !rep.Resumed {
		t.Fatalf("rerun = %+v, %v; want a resumed publication", rep, err)
	}
	assertAbsent(t, dir+migrate.StagingSuffix)
	assertSameTree(t, "backup", dir+migrate.BackupSuffix, source)
	assertMigrated(t, dir, m, false)

	// Backup without the store or its staging: refused.
	if err := os.Rename(dir, filepath.Join(filepath.Dir(dir), "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateDir(ctx, dir); !errors.Is(err, migrate.ErrInconsistentLayout) {
		t.Fatalf("Migrate with only the backup = %v, want ErrInconsistentLayout", err)
	}
}

// TestMigrateRejectsCorruptComponent flips one byte inside a snapshot
// component, where the decoder still reads well-formed records, so only the
// component's CRC32C can catch it: the migration must abort with
// snapshot.ErrCorrupted, leave the source byte-identical and publish nothing.
func TestMigrateRejectsCorruptComponent(t *testing.T) {
	t.Parallel()
	template := filepath.Join(t.TempDir(), "template")
	writeLegacy(t, template, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
	for _, needle := range []string{"needle-key-alpha", "NeedleLabel", "needle-prop-value", "NEEDLE_TYPE"} {
		t.Run(needle, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "store")
			copyTree(t, template, dir)
			snapDir := filepath.Join(dir, "snapshot")
			entries, err := os.ReadDir(snapDir)
			if err != nil {
				t.Fatal(err)
			}
			hit := ""
			for _, e := range entries {
				if !e.Type().IsRegular() || e.Name() == "manifest.json" {
					continue
				}
				p := filepath.Join(snapDir, e.Name())
				b, err := os.ReadFile(p) //nolint:gosec // G304: fixture file under t.TempDir
				if err != nil {
					t.Fatal(err)
				}
				i := bytes.Index(b, []byte(needle))
				if i < 0 {
					continue
				}
				b[i+1] ^= 0x20                                    // a letter's case: the record still decodes
				if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: a fixture component under t.TempDir
					t.Fatal(err)
				}
				hit = e.Name()
				break
			}
			if hit == "" {
				t.Fatalf("needle %q in no snapshot component", needle)
			}
			t.Logf("corrupted %s", hit)
			source := treeDigest(t, dir)
			_, err = migrateDir(context.Background(), dir)
			if !errors.Is(err, snapshot.ErrCorrupted) {
				t.Fatalf("Migrate over a corrupted %s = %v, want snapshot.ErrCorrupted", hit, err)
			}
			assertSameTree(t, "source", dir, source)
			assertAbsent(t, dir+migrate.BackupSuffix)
			assertAbsent(t, dir+migrate.StagingSuffix)
		})
	}
}
