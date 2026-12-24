package migrate_test

// upgrade_gate_test.go — legacy stores reach the paged engine only through the
// migration tool, and unknown format versions are refused (sprint 382 task
// 3516; replaces the deleted crossrelease and upgrade families, D561). It
// reuses the legacy fixtures of task 3487 (fixture_test.go), which are written
// by the previous engine itself.
//
// TestMigrateUpgradeGate: every legacy fixture is refused by
// store.OpenPagedCtx with ErrLegacyFormat before its migration, the directory
// byte-identical afterwards; it then migrates and matches its model modulo
// ids (D550) with multi-typed relationships split (D551). A version-1 control file
// is refused the same way; WAL segments without a control file are damage.
//
// TestPagedOpenRefusesUnknownVersions: a paged store whose WAL control file or
// data-file header carries a version this build does not know is refused with
// the typed error (wal.ErrControlCorrupt, pagefile.ErrFormat) and left
// unchanged.
//
// Layer: short.

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// gateOpts are the store options of the gate's opens.
func gateOpts() store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// openLegacyRefused requires store.OpenPagedCtx to refuse dir with a
// *store.LegacyFormatError of control version wantVersion, and dir to be
// unchanged.
func openLegacyRefused(t *testing.T, dir string, wantVersion uint16) {
	t.Helper()
	before := treeDigest(t, dir)
	o, err := store.OpenPagedCtx(context.Background(), dir, gateOpts(), pagedOptions())
	if err == nil {
		_ = o.CloseCtx(context.Background()) // the failure below is the report
		t.Fatal("the paged open accepted a legacy store")
	}
	lfe, ok := errors.AsType[*store.LegacyFormatError](err)
	if !ok || !errors.Is(err, store.ErrLegacyFormat) {
		t.Fatalf("open: %v, want a *store.LegacyFormatError", err)
	}
	if lfe.ControlVersion != wantVersion {
		t.Fatalf("refused with control version %d, want %d", lfe.ControlVersion, wantVersion)
	}
	assertSameTree(t, "the legacy store after the refused open", dir, before)
}

// controlPath is the WAL control file of the store in dir.
func controlPath(dir string) string { return wal.ControlPath(filepath.Join(dir, paged.WALFileName)) }

// restampControl rewrites the version of the WAL control file of dir and its
// CRC32C (store/wal control layout: version at 4, CRC of bytes 0–55 at 56).
func restampControl(t *testing.T, dir string, v uint16) {
	t.Helper()
	p := controlPath(dir)
	b, err := os.ReadFile(p) //nolint:gosec // G304: a fixture file under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint16(b[4:6], v)
	binary.LittleEndian.PutUint32(b[56:60], crc32.Checksum(b[0:56], crc32.MakeTable(crc32.Castagnoli)))
	if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: a fixture file under t.TempDir
		t.Fatal(err)
	}
}

func TestMigrateUpgradeGate(t *testing.T) {
	t.Parallel()
	kinds := []struct {
		kind     legacyKind
		dense    bool
		needsOld bool // refused with ErrTailNeedsOldRecovery (D641)
	}{
		{kind: legacyKind{name: "v4 tail", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true}},
		{kind: legacyKind{name: "v3 tail", slug: "v3-tail", frameVersion: 3, snapshot: true, tail: true}},
		{kind: legacyKind{name: "snapshot only", slug: "snapshot-only", frameVersion: 4, snapshot: true}, dense: true},
		{kind: legacyKind{name: "WAL only", slug: "wal-only", frameVersion: 4, tail: true}, needsOld: true},
		{kind: legacyKind{name: "tail changes constraints", slug: "tail-changes-constraints", frameVersion: 4, snapshot: true, tail: true, tailConstraint: true}, needsOld: true},
	}
	for _, tc := range kinds {
		t.Run(tc.kind.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "store")
			m := writeLegacy(t, dir, tc.kind)
			openLegacyRefused(t, dir, wal.ControlVersion)
			_, err := migrateDir(context.Background(), dir)
			if tc.needsOld {
				if !errors.Is(err, migrate.ErrTailNeedsOldRecovery) {
					t.Fatalf("Migrate = %v, want ErrTailNeedsOldRecovery", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Migrate: %v", err)
			}
			assertMigrated(t, dir, m, tc.dense)
		})
	}
	t.Run("control version 1", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "store")
		writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
		restampControl(t, dir, wal.ControlVersionLegacy)
		openLegacyRefused(t, dir, wal.ControlVersionLegacy)
	})
	t.Run("WAL without a control file", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "store")
		writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
		if err := os.Remove(controlPath(dir)); err != nil {
			t.Fatal(err)
		}
		// The segments hold data of a committed store, whichever engine wrote it:
		// damage, not a store to migrate (rmp #3995).
		before := treeDigest(t, dir)
		_, err := store.OpenPagedCtx(context.Background(), dir, gateOpts(), pagedOptions())
		if !errors.Is(err, store.ErrCorruption) || errors.Is(err, store.ErrLegacyFormat) {
			t.Fatalf("open: %v, want store.ErrCorruption", err)
		}
		assertSameTree(t, "the store after the refused open", dir, before)
	})
}

func TestPagedOpenRefusesUnknownVersions(t *testing.T) {
	t.Parallel()
	// newPaged creates an empty paged store in a new directory and closes it.
	newPaged := func(t *testing.T) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "store")
		o, err := store.OpenPagedCtx(context.Background(), dir, gateOpts(), pagedOptions())
		if err != nil {
			t.Fatal(err)
		}
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	rows := []struct {
		name  string
		patch func(t *testing.T, dir string)
		want  error
	}{
		{"WAL control version 4", func(t *testing.T, dir string) { restampControl(t, dir, wal.ControlVersionPaged+1) }, wal.ErrControlCorrupt},
		{"WAL control version 65535", func(t *testing.T, dir string) { restampControl(t, dir, 0xffff) }, wal.ErrControlCorrupt},
		{"data-file format major 2", func(t *testing.T, dir string) { restampHeader(t, dir, 36, 2) }, pagefile.ErrFormat},
		// Format 1.1 (packed chains, task 3524) is the newest minor; 1.0 is
		// accepted only when every data file carries it.
		{"data-file format minor 2", func(t *testing.T, dir string) { restampHeader(t, dir, 38, pagefile.FormatMinor+1) }, pagefile.ErrFormat},
		{"data-file format minor 0 in one file", func(t *testing.T, dir string) { restampHeader(t, dir, 38, pagefile.FormatMinorWholeChains) }, pagefile.ErrFormat},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			dir := newPaged(t)
			r.patch(t, dir)
			before := treeDigest(t, dir)
			o, err := store.OpenPagedCtx(context.Background(), dir, gateOpts(), pagedOptions())
			if err == nil {
				_ = o.CloseCtx(context.Background()) // the failure below is the report
				t.Fatalf("the open accepted the store, want %v", r.want)
			}
			if !errors.Is(err, r.want) {
				t.Fatalf("open: %v, want %v", err, r.want)
			}
			t.Logf("open refused: %v", err)
			assertSameTree(t, "the store after the refused open", dir, before)
		})
	}
}

// restampHeader writes v as the u16 at offset off of page 0 of nodes.bin in
// the store dir and recomputes the page's CRC32C, so only the version check
// can refuse it.
func restampHeader(t *testing.T, dir string, off int, v uint16) {
	t.Helper()
	p := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindNodes.String())
	f, err := os.OpenFile(p, os.O_RDWR, 0) //nolint:gosec // G304: a fixture file under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // written and synced below; a close error loses nothing
	var page [pagefile.PageSize]byte
	if _, err := f.ReadAt(page[:], 0); err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint16(page[off:off+2], v)
	pagefile.SetCRC(&page, 0, pagefile.FileKindNodes)
	if _, err := f.WriteAt(page[:], 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}
