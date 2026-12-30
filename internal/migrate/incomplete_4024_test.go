package migrate_test

// A store of the previous engine of which a part is missing (rmp #4024): the migration
// refuses it, or says what the new store lacks; it never loses data without a word.
//
// Layer: short.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The two fixtures of these tests: a snapshot with two transactions behind it, and a log
// without a snapshot.
var (
	withTail = legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true}
	logOnly  = legacyKind{name: "log only", slug: "wal-only", frameVersion: 4, tail: true}
)

func segPath(dir string, no uint64) string { return wal.SegmentPath(filepath.Join(dir, "wal"), no) }

// removeAll removes paths, which must exist.
func removeAll(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
}

// frameEnds returns the offsets in segment 1 of the store in dir at which a frame ends, and
// whether that frame is a commit record, and whether a log that ends there is whole: behind a
// commit record, or the id records that follow one.
func frameEnds(t *testing.T, dir string) (ends []int64, commits, whole []bool) {
	t.Helper()
	log, err := wal.OpenLog(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	off := int64(32) // the segment's header
	for f := range log.Frames() {
		off += int64(wal.FrameSize(f))
		ends = append(ends, off)
		commit := f.Payload[0] == txn.OpRecordV3 && txn.OpKind(f.Payload[1]) == txn.OpCommit
		control := f.Payload[0] == wal.ControlRecordTag
		commits = append(commits, commit)
		whole = append(whole, commit || control && len(whole) > 0 && whole[len(whole)-1])
	}
	if fi, err := os.Stat(segPath(dir, 1)); err != nil || log.TailError() != nil || fi.Size() != off {
		t.Fatalf("the fixture's log does not end with its last frame: %v, %v, %d", err, log.TailError(), off)
	}
	return ends, commits, whole
}

func cut(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
}

// dropFromManifest rewrites the manifest without the component name.
func dropFromManifest(t *testing.T, dir, name string) {
	t.Helper()
	editManifest(t, dir, func(m *snapshot.Manifest) {
		n := len(m.Files)
		m.Files = slices.DeleteFunc(m.Files, func(e snapshot.FileEntry) bool { return e.Name == name })
		if len(m.Files) != n-1 {
			t.Fatalf("the manifest does not name %s", name)
		}
	})
}

// editManifest rewrites the manifest after edit.
func editManifest(t *testing.T, dir string, edit func(*snapshot.Manifest)) {
	t.Helper()
	p := filepath.Join(dir, "snapshot", "manifest.json")
	m, err := snapshot.ReadManifestFile(p)
	if err != nil {
		t.Fatal(err)
	}
	edit(&m)
	f, err := os.Create(p) //nolint:gosec // G304: a fixture file under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(snapshot.WriteManifest(f, m), f.Close()); err != nil {
		t.Fatal(err)
	}
}

// migrateTorn is migrateDir with Config.AcceptTornTail.
func migrateTorn(ctx context.Context, dir string) (*migrate.Report, error) {
	return migrate.Migrate(ctx, migrate.Config[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
		Dir: dir, MemoryBytes: testMemory, AcceptTornTail: true,
	})
}

// assertRefused requires err to match want, the source to be as it was, and nothing to be
// published.
func assertRefused(t *testing.T, dir string, source map[string]string, err error, want ...error) {
	t.Helper()
	for _, w := range want {
		if !errors.Is(err, w) {
			t.Fatalf("Migrate = %v, want %v", err, w)
		}
	}
	assertSameTree(t, "the refused source", dir, source)
	assertAbsent(t, dir+migrate.BackupSuffix)
	assertAbsent(t, dir+migrate.StagingSuffix)
	assertAbsent(t, dir+migrate.ScratchSuffix)
}

func TestMigrateRefusesAnIncompleteStore(t *testing.T) {
	testfw.Begin(t)
	in := filepath.Join
	remove := func(names ...string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			for _, n := range names {
				removeAll(t, in(dir, n))
			}
		}
	}
	const seg1, seg2 = "wal.d/0000000000000001.wal", "wal.d/0000000000000002.wal"
	gap := []error{migrate.ErrSourceIncomplete, wal.ErrSegmentGap}
	noControl := []error{migrate.ErrSourceIncomplete, wal.ErrMissingControl}
	incomplete := []error{migrate.ErrSourceIncomplete}
	for _, tc := range []struct {
		name   string
		kind   legacyKind
		damage func(t *testing.T, dir string)
		want   []error
	}{
		{"first segment, no snapshot", logOnly, remove(seg1), gap},
		{"every segment", withTail, remove(seg1, seg2), gap},
		{"segment directory, no snapshot", logOnly, remove("wal.d"), gap},
		{"control file", withTail, remove("wal.control"), noControl},
		{"control file and wal", withTail, remove("wal.control", "wal"), noControl},
		{"control file and segments", withTail, remove("wal.control", "wal.d"), noControl},
		{"control file and segments, no snapshot", logOnly, remove("wal.control", "wal.d"), []error{migrate.ErrTailNotClean, wal.ErrMissingControl}},
		{"the whole log", withTail, remove("wal.control", "wal.d", "wal"), noControl},
		{"snapshot left in its backup", withTail, func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Rename(in(dir, "snapshot"), in(dir, "snapshot.bak")); err != nil {
				t.Fatal(err)
			}
		}, incomplete},
		{"manifest", withTail, remove("snapshot/manifest.json"), incomplete},
		{"constraints in the manifest", withTail, func(t *testing.T, dir string) {
			t.Helper()
			dropFromManifest(t, dir, snapshot.ConstraintsFile)
		}, incomplete},
		{"tombstones in the manifest", withTail, func(t *testing.T, dir string) {
			t.Helper()
			dropFromManifest(t, dir, snapshot.TombstonesFile)
		}, incomplete},
		{"properties", withTail, func(t *testing.T, dir string) {
			t.Helper()
			dropFromManifest(t, dir, snapshot.PropertiesFile)
			removeAll(t, in(dir, "snapshot", snapshot.PropertiesFile))
		}, incomplete},
		{"mapper", withTail, func(t *testing.T, dir string) {
			t.Helper()
			dropFromManifest(t, dir, snapshot.MapperFile)
			removeAll(t, in(dir, "snapshot", snapshot.MapperFile))
		}, incomplete},
		{"tombstones and their name", withTail, func(t *testing.T, dir string) {
			t.Helper()
			dropFromManifest(t, dir, snapshot.TombstonesFile)
			removeAll(t, in(dir, "snapshot", snapshot.TombstonesFile))
		}, incomplete},
		{"a node more in the manifest", withTail, func(t *testing.T, dir string) {
			t.Helper()
			editManifest(t, dir, func(m *snapshot.Manifest) { m.Order += 2 })
		}, incomplete},
		{"a relationship more in the manifest", withTail, func(t *testing.T, dir string) {
			t.Helper()
			editManifest(t, dir, func(m *snapshot.Manifest) { m.Size++ })
		}, incomplete},
		{"a relationship less in the manifest", withTail, func(t *testing.T, dir string) {
			t.Helper()
			editManifest(t, dir, func(m *snapshot.Manifest) { m.Size-- })
		}, incomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			dir := in(t.TempDir(), "store")
			writeLegacy(t, dir, tc.kind)
			tc.damage(t, dir)
			source := treeDigest(t, dir)
			_, err := migrateDir(t.Context(), dir)
			assertRefused(t, dir, source, err, tc.want...)
			// What is certainly missing is refused with the option too.
			_, err = migrateTorn(t.Context(), dir)
			assertRefused(t, dir, source, err, tc.want...)
		})
	}
}

// TestMigrateCounts: the report counts what the new store holds, the tail included. An
// imported snapshot counts deleted nodes in its manifest, and that is no difference.
func TestMigrateCounts(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	m := writeLegacy(t, dir, withTail)
	editManifest(t, dir, func(m *snapshot.Manifest) { m.Order++ }) // one node of the fixture is deleted
	rep, err := migrateDir(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	want := migrate.Counts{Nodes: uint64(len(m.nodes)), Constraints: len(m.cons), Indexes: len(m.idx)}
	for _, n := range m.nodes {
		want.NodeLabels += uint64(len(n.labels))
		want.NodeProps += uint64(len(n.props))
	}
	for _, r := range m.rels {
		split := uint64(max(1, len(r.types)))
		if len(r.types) == 0 {
			want.UntypedRels++
		}
		want.Rels += split
		want.RelProps += split * uint64(len(r.props))
	}
	if rep.Counts != want {
		t.Errorf("Counts = %+v, want %+v", rep.Counts, want)
	}

	// The types and the properties of the relationships are in edgehandles.bin alone. When
	// its name in the manifest is gone too, only the counts show it: a store of untyped
	// relationships looks the same.
	dir = filepath.Join(t.TempDir(), "store")
	writeLegacy(t, dir, legacyKind{name: "snapshot only", slug: "snapshot-only", frameVersion: 4, snapshot: true})
	dropFromManifest(t, dir, snapshot.EdgeHandlesFile)
	removeAll(t, filepath.Join(dir, "snapshot", snapshot.EdgeHandlesFile))
	if rep, err = migrateDir(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if n := rep.Counts; n.Rels == 0 || n.UntypedRels != n.Rels || n.RelProps != 0 {
		t.Errorf("Counts = %+v, want relationships without types and properties", n)
	}
}

// TestMigrateLogMismatch: the snapshot's relationships have other handles than the log names,
// behind a right checksum, so the log deletes a node whose relationships stay.
func TestMigrateLogMismatch(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	writeLegacy(t, dir, withTail)
	p := filepath.Join(dir, "snapshot", snapshot.CSRFile)
	b, err := os.ReadFile(p) //nolint:gosec // G304: a fixture file under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	editManifest(t, dir, func(m *snapshot.Manifest) {
		for i := range m.Size { // the handle column ends the file
			h := b[uint64(len(b))-8*(i+1):]
			binary.LittleEndian.PutUint64(h, binary.LittleEndian.Uint64(h)+1000)
		}
		m.Files[slices.IndexFunc(m.Files, func(e snapshot.FileEntry) bool { return e.Name == snapshot.CSRFile })].CRC32C = crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli))
	})
	if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: as above
		t.Fatal(err)
	}
	source := treeDigest(t, dir)
	_, err = migrateDir(t.Context(), dir)
	assertRefused(t, dir, source, err, migrate.ErrLogMismatch, paged.ErrNodeHasRelationships)
}

// TestMigrateTornTail: the three ends that a crash and a loss have in common are refused,
// and migrated with the option, which says what is left out.
func TestMigrateTornTail(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dir string, commit int64) // commit: where the last commit record begins
		txns   int
		say    []string
	}{
		{"inside a record", func(t *testing.T, dir string, commit int64) {
			t.Helper()
			cut(t, segPath(dir, 1), commit+5)
		}, 1, []string{"0000000000000001.wal", "ends inside a record", "; 5 bytes after it", "operations of an unfinished transaction"}},
		{"before the commit record", func(t *testing.T, dir string, commit int64) {
			t.Helper()
			cut(t, segPath(dir, 1), commit)
		}, 1, []string{"no commit record", "operations of an unfinished transaction"}},
		{"prepared segment", func(t *testing.T, dir string, _ int64) {
			t.Helper()
			removeAll(t, segPath(dir, 2))
		}, 2, []string{"segment that always follows the last one is missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			dir := filepath.Join(t.TempDir(), "store")
			m := writeLegacy(t, dir, withTail)
			ends, commits, _ := frameEnds(t, dir)
			last := len(commits) - 1
			for !commits[last] { // a clean close writes an id record behind it
				last--
			}
			tc.damage(t, dir, ends[last-1])
			source := treeDigest(t, dir)
			_, err := migrateDir(t.Context(), dir)
			assertRefused(t, dir, source, err, migrate.ErrTailNotClean, migrate.ErrTornTail)
			rep, terr := migrateTorn(t.Context(), dir)
			if terr != nil {
				t.Fatal(terr)
			}
			if rep.TailTxns != tc.txns {
				t.Errorf("%d transactions replayed, want %d", rep.TailTxns, tc.txns)
			}
			for _, s := range tc.say {
				if !strings.Contains(err.Error(), s) || !strings.Contains(rep.TornTail, s) {
					t.Errorf("neither may lack %q:\n%v\n%s", s, err, rep.TornTail)
				}
			}
			assertSameTree(t, "the backup", rep.BackupDir, source)
			if tc.txns == 2 { // nothing is missing
				assertMigrated(t, dir, m, false)
			}
		})
	}
	// The previous engine cuts a torn end when it opens the store, but leaves the operations
	// before it, and writes an id record when it closes: such a log is whole.
	t.Run("recovered by the previous engine", func(t *testing.T) {
		testfw.Begin(t)
		dir := filepath.Join(t.TempDir(), "store")
		writeLegacy(t, dir, withTail)
		log, err := wal.OpenLog(filepath.Join(dir, "wal"))
		if err != nil {
			t.Fatal(err)
		}
		var frames []wal.Frame
		for f := range log.Frames() {
			f.Payload = slices.Clone(f.Payload)
			frames = append(frames, f)
		}
		n := len(frames)
		last, commit, op := frames[n-1], frames[n-2], frames[n-3]
		if last.Payload[0] != wal.ControlRecordTag || last.Payload[1] != wal.CtlNextIDsExact || txn.OpKind(commit.Payload[1]) != txn.OpCommit {
			t.Fatalf("the fixture's log does not end with a commit and an id record")
		}
		last.Pos, last.PrevLen = commit.Pos, uint32(wal.FrameSize(op))
		cut(t, segPath(dir, 1), 32+int64(commit.Pos))
		f, err := os.OpenFile(segPath(dir, 1), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, werr := wal.Encode(f, last)
		if err := errors.Join(werr, f.Close()); err != nil {
			t.Fatal(err)
		}
		rep, err := migrateDir(t.Context(), dir)
		if err != nil || rep.TailTxns != 1 || rep.TornTail != "" {
			t.Fatalf("Migrate = %+v, %v; want one transaction and nothing left out", rep, err)
		}
	})
	t.Run("whole log", func(t *testing.T) {
		testfw.Begin(t)
		dir := filepath.Join(t.TempDir(), "store")
		m := writeLegacy(t, dir, withTail)
		rep, err := migrateTorn(t.Context(), dir)
		if err != nil || rep.TornTail != "" {
			t.Fatalf("Migrate = %+v, %v; want nothing left out", rep, err)
		}
		assertMigrated(t, dir, m, false)
	})
}

// TestMigrateMissingFile removes each file of a store in turn: the migration fails, or the
// new store lacks nothing.
func TestMigrateMissingFile(t *testing.T) {
	testfw.Begin(t)
	src := filepath.Join("testdata", "legacy", withTail.slug)
	refused, whole := 0, 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		t.Run(rel, func(t *testing.T) {
			testfw.Begin(t)
			dir := filepath.Join(t.TempDir(), "store")
			m := writeLegacy(t, dir, withTail)
			removeAll(t, filepath.Join(dir, rel))
			if _, err := migrateDir(t.Context(), dir); err != nil {
				refused++
				return
			}
			whole++
			assertMigrated(t, dir, m, false)
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d files: refused without %d, whole without %d", refused+whole, refused, whole)
}

// TestMigrateCutLog cuts the log at places all over it. Only a cut right behind a commit record,
// or behind the id records that follow it, cannot be seen: the log is then one that ended there.
func TestMigrateCutLog(t *testing.T) {
	env := testfw.Begin(t)
	template := filepath.Join(t.TempDir(), "template")
	writeLegacy(t, template, withTail)
	ends, _, whole := frameEnds(t, template)
	m, err := snapshot.ReadManifestFile(filepath.Join(template, "snapshot", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	last := ends[len(ends)-1]
	at := []int64{32, 33, last - 1}
	for i := range ends[:len(ends)-1] {
		if i%4 == 0 || whole[i] {
			at = append(at, ends[i])
		}
	}
	for range 20 {
		at = append(at, 32+env.Rand().Int64N(last-32))
	}
	for _, size := range at {
		t.Run(fmt.Sprintf("size=%d", size), func(t *testing.T) {
			testfw.Begin(t)
			dir := filepath.Join(t.TempDir(), "store")
			copyTree(t, template, dir)
			cut(t, segPath(dir, 1), size)
			source := treeDigest(t, dir)
			_, err := migrateDir(t.Context(), dir)
			// Segment 1 begins at position 0, behind its header.
			if i := slices.Index(ends, size); i >= 0 && whole[i] && size-32 >= int64(m.WALRedoPos) {
				if err != nil {
					t.Errorf("a log that ended there is refused: %v", err)
				}
				return
			}
			assertRefused(t, dir, source, err, migrate.ErrTailNotClean)
		})
	}
}

// pauseAt is a slog.Handler that closes reached and waits for goOn at the record msg.
type pauseAt struct {
	slog.Handler
	reached, goOn chan struct{}
	msg           string
}

func (p *pauseAt) Enabled(context.Context, slog.Level) bool { return true }

func (p *pauseAt) Handle(_ context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: the signature is slog's
	if r.Message == p.msg {
		close(p.reached)
		<-p.goOn
	}
	return nil
}

// TestMigrateSharedScratch: two stores with the same base name and different content migrate
// with one scratch directory. One runs from start to end while the other is in the middle of
// its sorts; both get their own content, and nothing of theirs stays.
func TestMigrateSharedScratch(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	scratch := filepath.Join(root, "scratch")
	one, two := filepath.Join(root, "one", "store"), filepath.Join(root, "two", "store")
	m1 := writeLegacy(t, one, withTail)
	m2 := writeLegacy(t, two, legacyKind{name: "snapshot only", slug: "snapshot-only", frameVersion: 4, snapshot: true})
	run := func(dir string, h slog.Handler) error {
		_, err := migrate.Migrate(t.Context(), migrate.Config[string, float64]{
			Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
			Dir: dir, ScratchDir: scratch, MemoryBytes: testMemory, Logger: slog.New(h),
		})
		return err
	}
	pause := &pauseAt{Handler: slog.DiscardHandler, reached: make(chan struct{}), goOn: make(chan struct{}), msg: "migrate: slots joined with their types"}
	first := make(chan error, 1)
	go func() { first <- run(one, pause) }()
	select {
	case <-pause.reached:
	case err := <-first:
		t.Fatalf("the first migration ended early: %v", err)
	}
	ents, err := os.ReadDir(scratch)
	if err != nil || len(ents) != 1 {
		t.Errorf("the scratch directory holds %v (%v), want one folder", ents, err)
	} else if fi, err := ents[0].Info(); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the folder's mode is %v (%v), want 0700", fi.Mode(), err)
	}
	second := run(two, slog.DiscardHandler)
	close(pause.goOn)
	if err := <-first; err != nil || second != nil {
		t.Fatalf("the migrations end with %v and %v", err, second)
	}
	assertMigrated(t, one, m1, false)
	assertMigrated(t, two, m2, true)
	if ents, err := os.ReadDir(scratch); err != nil || len(ents) != 0 {
		t.Errorf("the scratch directory still holds %v (%v)", ents, err)
	}
}

// TestMigrateStaleScratch: a run removes what a killed one left in the default scratch
// directory, and nothing in a directory it was given, which others may use.
func TestMigrateStaleScratch(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	for _, given := range []string{"", shared} {
		dir := filepath.Join(t.TempDir(), "store")
		writeLegacy(t, dir, withTail)
		scratch := given
		if scratch == "" {
			scratch = dir + migrate.ScratchSuffix
		}
		stale := filepath.Join(scratch, "gograph-migrate-123", "runs")
		if err := os.MkdirAll(stale, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := migrate.Migrate(t.Context(), migrate.Config[string, float64]{
			Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
			Dir: dir, ScratchDir: given, MemoryBytes: testMemory,
		}); err != nil {
			t.Fatal(err)
		}
		if given == "" {
			assertAbsent(t, scratch)
		} else if _, err := os.Stat(stale); err != nil {
			t.Errorf("the run removed a folder of another one: %v", err)
		}
	}
}
