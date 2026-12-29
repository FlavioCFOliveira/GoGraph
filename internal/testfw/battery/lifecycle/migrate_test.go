package lifecycle_test

// The legacy migration path (sprint 384 task 3663): the committed stores of
// the previous engine migrate through internal/migrate, bit-flipped legacy
// inputs fail with a typed error or migrate to the unflipped content (never a
// panic), and the streamed snapshot reader (internal/snapstream) returns what
// the whole-file readers of store/snapshot return.
//
// Legacy stores are not generated: store/snapshot exports no constructor of
// the snapshot.Capture that WriteCapture publishes, and
// internal/migrate/legacylog exposes no log writer, so every row reads the
// committed fixtures.
//
// Layer: short (20 bit flips); soak (200).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// legacyRoot holds the committed legacy fixtures of internal/migrate.
var legacyRoot = filepath.Join("..", "..", "..", "migrate", "testdata", "legacy")

// The frozen format fixtures of store/snapshot and store/wal.
var (
	frozenSnapshot = filepath.Join("..", "..", "..", "..", "store", "snapshot", "testdata", "v1", "sample")
	frozenWAL      = filepath.Join("..", "..", "..", "..", "store", "wal", "testdata", "v1", "sample.wal")
)

// legacyCase is one committed fixture and its documented outcome.
type legacyCase struct {
	slug string
	// needsOld: the fixture's tail can only be replayed by the previous
	// engine's recovery (migrate.ErrTailNeedsOldRecovery, D641).
	needsOld bool
	// snapshotOnly: the fixture has no WAL tail, so its content is the
	// snapshot's.
	snapshotOnly bool
}

var legacyCases = []legacyCase{
	{slug: "snapshot-only", snapshotOnly: true},
	{slug: "v3-tail"},
	{slug: "v4-tail"},
	{slug: "wal-only", needsOld: true},
	{slug: "tail-changes-constraints", needsOld: true},
}

// migrateDir migrates the legacy store in dir with the fixtures' codecs.
func migrateDir(ctx context.Context, dir string) (rep *migrate.Report, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("migrate panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return migrate.Migrate(ctx, migrate.Config[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
		Dir: dir, MemoryBytes: migrate.MinMemoryBytes,
	})
}

// openMigrated opens the paged store migrate wrote to dir.
func openMigrated(ctx context.Context, dir string) (*store.Opened[string, float64], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	}, nil)
}

// migrateAndRender migrates a copy of fixture slug and returns the report and
// the rendering of the migrated store, which it checks with storecheck.
func migrateAndRender(ctx context.Context, t *testing.T, env *testfw.Env, slug string) (*migrate.Report, []string) {
	t.Helper()
	dir := filepath.Join(env.TempDir(), "store")
	copyTree(t, filepath.Join(legacyRoot, slug), dir)
	rep, err := migrateDir(ctx, dir)
	if err != nil {
		t.Fatalf("migrate %s: %v", slug, err)
	}
	return rep, renderMigrated(ctx, t, dir, rep)
}

// renderMigrated opens the migrated store in dir, requires its counts to equal
// Report.Counts, and rep's of the build when no tail was replayed (Report.Nodes and Rels count the
// records the build wrote, before the tail's deletions), renders it, closes it
// and checks it at storecheck level 3.
func renderMigrated(ctx context.Context, t *testing.T, dir string, rep *migrate.Report) []string {
	t.Helper()
	o, err := openMigrated(ctx, dir)
	if err != nil {
		t.Fatalf("open the migrated store: %v", err)
	}
	g := o.Paged()
	n, err1 := g.Order(ctx)
	m, err2 := g.Size(ctx)
	if err := errors.Join(err1, err2); err != nil || n != rep.Counts.Nodes || m != rep.Counts.Rels || (rep.TailTxns == 0 && (n != rep.Nodes || m != rep.Rels)) {
		_ = o.CloseCtx(ctx) // the test fails on the counts
		t.Fatalf("migrated store holds %d nodes and %d relationships (%v); the report says %d and %d, %+v", n, m, err, rep.Nodes, rep.Rels, rep.Counts)
	}
	lines := render(ctx, t, g)
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close the migrated store: %v", err)
	}
	requireClean(ctx, t, "migrated store", osInput(dir))
	return lines
}

// TestMigrateFixtures migrates every committed legacy fixture: a fixture whose
// tail needs the previous engine is refused with ErrTailNeedsOldRecovery and
// left untouched; every other migrates, keeps its source as the backup,
// yields a store whose counts equal the report and which passes storecheck
// level 3, and, for the snapshot-only fixture, holds exactly the live keys of
// the snapshot's mapper.
func TestMigrateFixtures(t *testing.T) {
	testfw.Begin(t)
	for _, c := range legacyCases {
		t.Run(c.slug, func(t *testing.T) {
			env := testfw.Begin(t)
			env.Parallel()
			ctx := ctxFor(t)
			dir := filepath.Join(env.TempDir(), "store")
			copyTree(t, filepath.Join(legacyRoot, c.slug), dir)
			source := treeDigest(t, dir)
			rep, err := migrateDir(ctx, dir)
			if c.needsOld {
				if !errors.Is(err, migrate.ErrTailNeedsOldRecovery) {
					t.Fatalf("Migrate = %v, want migrate.ErrTailNeedsOldRecovery", err)
				}
				requireSameTree(t, "refused source", dir, source)
				return
			}
			if err != nil {
				t.Fatalf("Migrate: %v", err)
			}
			requireSameTree(t, "backup", rep.BackupDir, source)
			lines := renderMigrated(ctx, t, dir, rep)
			if !c.snapshotOnly {
				return
			}
			want := snapshotLiveKeys(t, filepath.Join(rep.BackupDir, "snapshot"))
			var got []string
			for _, l := range lines {
				if key, ok := strings.CutPrefix(l, "node "); ok {
					k, _, _ := strings.Cut(key, " ")
					got = append(got, k)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("migrated keys %v differ from the snapshot's live keys %v", got, want)
			}
		})
	}
}

// snapshotLiveKeys returns the quoted, sorted keys of the snapshot's mapper
// whose node is not tombstoned, read through internal/snapstream.
func snapshotLiveKeys(t *testing.T, dir string) []string {
	t.Helper()
	src, err := snapstream.Open(dir)
	if err != nil {
		t.Fatalf("snapstream.Open(%s): %v", dir, err)
	}
	dead := map[graph.NodeID]bool{}
	tr, err := src.Tombstones()
	if err != nil {
		t.Fatalf("tombstones: %v", err)
	}
	ids := make([]graph.NodeID, 64)
	for {
		n, err := tr.Read(ids)
		for _, id := range ids[:n] {
			dead[id] = true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read tombstones: %v", err)
		}
	}
	_ = tr.Close() // read to EOF: the checksum matched
	recs := readMapper(t, src)
	var keys []string
	for id, key := range recs {
		if !dead[id] {
			keys = append(keys, fmt.Sprintf("%q", key))
		}
	}
	slices.Sort(keys)
	return keys
}

// readMapper returns the mapper records of src, keys decoded to strings.
func readMapper(t *testing.T, src snapstream.Source) map[graph.NodeID]string {
	t.Helper()
	mr, err := src.Mapper()
	if err != nil {
		t.Fatalf("mapper: %v", err)
	}
	defer func() { _ = mr.Close() }() // read-only handle
	out := map[graph.NodeID]string{}
	batch := make([]snapstream.MapperRecord, 32)
	for {
		n, err := mr.Read(batch)
		for _, rec := range batch[:n] {
			key := string(rec.Key)
			if mr.Info().Version == 2 {
				k, _, derr := txn.NewStringCodec().Decode(rec.Key)
				if derr != nil {
					t.Fatalf("decode mapper key of node %d: %v", rec.ID, derr)
				}
				key = k
			}
			out[rec.ID] = key
		}
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("read mapper: %v", err)
		}
	}
}

// TestMigrateFrozenFixtures assembles a legacy directory from the frozen v1
// format fixtures of store/snapshot (a CSR-only snapshot of the edges 0→1,
// 0→2, 1→2) and store/wal (raw frames "alpha" … "omega", no op records) and
// migrates it. The fixtures were frozen as format samples, not as stores: the
// migration must refuse them with a typed error, leaving the source
// unchanged, or migrate the snapshot's three relationships.
func TestMigrateFrozenFixtures(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	dir := filepath.Join(env.TempDir(), "store")
	copyTree(t, frozenSnapshot, filepath.Join(dir, "snapshot"))
	b, err := os.ReadFile(frozenWAL) //nolint:gosec // G304: frozenWAL is a constant path to a committed fixture
	if err != nil {
		t.Fatalf("read %s: %v", frozenWAL, err)
	}
	writeFile(t, filepath.Join(dir, paged.WALFileName), b)
	// The previous engine kept an empty wal.lock beside its WAL (every
	// committed legacy fixture holds one); the migration takes that lock.
	writeFile(t, filepath.Join(dir, "wal.lock"), nil)
	source := treeDigest(t, dir)
	rep, err := migrateDir(ctx, dir)
	if err != nil {
		if !typedLegacyError(err) {
			t.Fatalf("Migrate of the frozen fixtures returned an error matching no documented sentinel: %v", err)
		}
		requireSameTree(t, "refused source", dir, source)
		t.Logf("the frozen v1 fixtures are refused: %v", err)
		return
	}
	lines := renderMigrated(ctx, t, dir, rep)
	if rep.Rels != 3 {
		t.Fatalf("the frozen snapshot migrated to %d relationships, want its 3 edges:\n%s", rep.Rels, strings.Join(lines, "\n"))
	}
	t.Logf("the frozen v1 fixtures migrate to %d nodes and %d relationships", rep.Nodes, rep.Rels)
}

// legacySentinels are the documented error sentinels of the migration path.
var legacySentinels = []error{
	migrate.ErrBudget, migrate.ErrSourceInvalid, migrate.ErrScratchCorrupt, migrate.ErrStoreLocked,
	migrate.ErrNotFound, migrate.ErrAlreadyMigrated, migrate.ErrBackupExists, migrate.ErrInconsistentLayout,
	migrate.ErrStoreInTheWay,
	migrate.ErrInsufficientSpace, migrate.ErrInvalidConfig, migrate.ErrTailNotClean, migrate.ErrTailNeedsOldRecovery,
	migrate.ErrTailChanged, migrate.ErrLegacyMirrorConflict, migrate.ErrSourceIncomplete, migrate.ErrTornTail, migrate.ErrLogMismatch, migrate.ErrConstraintViolated, txn.ErrNotSupportedByPagedStore,
	snapshot.ErrCSRCorrupted, snapshot.ErrConstraintsCorrupted, snapshot.ErrCorrupted, snapshot.ErrEdgeHandlesCorrupted,
	snapshot.ErrFieldTooLong, snapshot.ErrIndexDefsCorrupted, snapshot.ErrLabelsCorrupted, snapshot.ErrManifestCorrupted,
	snapshot.ErrManifestTooLarge, snapshot.ErrManifestUnsupported, snapshot.ErrMapperApply, snapshot.ErrMapperCorrupted,
	snapshot.ErrNodeIDsCorrupted, snapshot.ErrPropertiesCorrupted, snapshot.ErrPublishedLegacyShape,
	snapshot.ErrTombstonesCorrupted, snapshot.ErrWeightCodecRequired, snapshot.ErrWeightNotPersistable,
	snaprestore.ErrOpen,
	wal.ErrMissingControl, wal.ErrControlCorrupt, wal.ErrSegmentHeader, wal.ErrForeignStore, wal.ErrSegmentGap,
	wal.ErrTornSegment, wal.ErrFramePosition, wal.ErrPrevLink, wal.ErrLegacyNotSealed, wal.ErrBadMagic,
	wal.ErrUnsupportedVersion, wal.ErrCRCMismatch, wal.ErrTornFrame, wal.ErrTornFrameMasksData, wal.ErrFrameTooLarge,
	wal.ErrRecordCorrupt, wal.ErrRecordInvalid, wal.ErrControlRecordCorrupt, wal.ErrEngineMismatch, wal.ErrUncleanTail,
	wal.ErrSegmentsUnsupported,
	legacylog.ErrForeignSnapshot, legacylog.ErrCommitAnnexCorrupt, legacylog.ErrCommittedTxnCorruptOp,
	legacylog.ErrIDBeyondReservation, legacylog.ErrIDRecordCorrupt, legacylog.ErrIndexPayloadNotFound,
	legacylog.ErrIndexPayloadStale, legacylog.ErrIndexPayloadUnreadable, legacylog.ErrMissingSnapshot,
	legacylog.ErrTransactionTooLarge, legacylog.ErrUnboundNodeKey, legacylog.ErrUnsupportedRecordVersion,
	bulk.ErrInvalidInput, bulk.ErrDuplicateKey, txn.ErrCodecDecode,
	store.ErrCorruption, store.ErrLegacyFormat,
}

// typedLegacyError reports whether err wraps a documented sentinel of the
// migration path.
func typedLegacyError(err error) bool {
	for _, s := range legacySentinels {
		if errors.Is(err, s) {
			return true
		}
	}
	return false
}

// flipRows returns the bit-flip row count of the active layer.
func flipRows() int {
	if testfw.Layer() >= testfw.Soak {
		return 200
	}
	return 20
}

// flipFixture is the fixture the bit-flip rows damage: snapshot and tail.
const flipFixture = "v4-tail"

// TestMigrateBitFlips flips one random bit of one random file of the v4-tail
// fixture per row (snapshot components, WAL control file, WAL segments, the
// legacy log file) and migrates it. The migration must not panic; an error
// must wrap a documented sentinel of the migration path and leave the source
// untouched; a success must yield exactly the content of the unflipped
// migration (the flip hit bytes no reader depends on) and a store clean at
// storecheck level 3.
func TestMigrateBitFlips(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	_, baseline := migrateAndRender(ctx, t, env, flipFixture)
	var files []string
	root := filepath.Join(legacyRoot, flipFixture)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == "wal.lock" {
			return err
		}
		rel, err := filepath.Rel(root, p)
		files = append(files, rel)
		return err
	})
	if err != nil {
		t.Fatalf("list %s: %v", root, err)
	}
	slices.Sort(files)
	sem := make(chan struct{}, maxParallel)
	t.Run("flips", func(t *testing.T) {
		testfw.Begin(t)
		for row := range flipRows() {
			t.Run(fmt.Sprintf("row=%d", row), func(t *testing.T) {
				env := testfw.Begin(t)
				env.Parallel()
				sem <- struct{}{}
				t.Cleanup(func() { <-sem })
				flipRow(ctxFor(t), t, env, files, baseline)
			})
		}
	})
}

// flipRow is one bit-flip row.
func flipRow(ctx context.Context, t *testing.T, env *testfw.Env, files, baseline []string) {
	t.Helper()
	r := env.Rand()
	dir := filepath.Join(env.TempDir(), "store")
	copyTree(t, filepath.Join(legacyRoot, flipFixture), dir)
	file := testfw.Pick(r, files)
	p := filepath.Join(dir, file)
	b, err := os.ReadFile(p) //nolint:gosec // G304: p is the test's copy of a committed fixture
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	if len(b) == 0 {
		t.Logf("%s is empty: nothing to flip", file)
		return
	}
	off, bit := r.IntN(len(b)), uint(r.IntN(8))
	b[off] ^= 1 << bit
	writeFile(t, p, b)
	env.AddNote(fmt.Sprintf("flip{file=%s off=%d bit=%d}", file, off, bit))
	source := treeDigest(t, dir)
	rep, err := migrateDir(ctx, dir)
	if err != nil {
		if strings.Contains(err.Error(), "migrate panicked") || !typedLegacyError(err) {
			t.Fatalf("flip of %s byte %d bit %d: Migrate returned an untyped error or panicked: %v", file, off, bit, err)
		}
		requireSameTree(t, "refused source", dir, source)
		return
	}
	got := renderMigrated(ctx, t, dir, rep)
	if !slices.Equal(got, baseline) {
		t.Fatalf("flip of %s byte %d bit %d migrated successfully to different content:\n%s",
			file, off, bit, diffLines(baseline, got))
	}
}

// diffLines lists the lines only one side holds.
func diffLines(want, got []string) string {
	w, g := map[string]bool{}, map[string]bool{}
	for _, l := range want {
		w[l] = true
	}
	for _, l := range got {
		g[l] = true
	}
	var out []string
	for _, l := range slices.Sorted(maps.Keys(w)) {
		if !g[l] {
			out = append(out, "- "+l)
		}
	}
	for _, l := range slices.Sorted(maps.Keys(g)) {
		if !w[l] {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out, "\n")
}

// TestSnapstreamRoundTrip: for every snapshot fixture — the frozen v1 sample
// and each legacy fixture with a snapshot — the streamed reader of
// internal/snapstream returns the same edges (source, target, handle,
// weight bytes, in order), mapper records and tombstones as the whole-file
// readers of store/snapshot (snapshot.LoadSnapshotFull).
func TestSnapstreamRoundTrip(t *testing.T) {
	testfw.Begin(t)
	dirs := map[string]string{"frozen-v1": frozenSnapshot}
	for _, c := range legacyCases {
		p := filepath.Join(legacyRoot, c.slug, "snapshot")
		if _, err := os.Stat(p); err == nil {
			dirs[c.slug] = p
		}
	}
	for _, name := range slices.Sorted(maps.Keys(dirs)) {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			roundTrip(t, dirs[name])
		})
	}
}

// edgeRec is one edge slot as both readers report it.
type edgeRec struct {
	src, dst graph.NodeID
	handle   uint64
	weight   string
}

// roundTrip compares the two readers on the snapshot in dir.
func roundTrip(t *testing.T, dir string) {
	t.Helper()
	full, err := snapshot.LoadSnapshotFull(dir)
	if err != nil {
		t.Fatalf("LoadSnapshotFull: %v", err)
	}
	src, err := snapstream.Open(dir)
	if err != nil {
		t.Fatalf("snapstream.Open: %v", err)
	}
	var want []edgeRec
	cr := full.CSR
	for s := 0; s+1 < len(cr.Vertices); s++ {
		for k := cr.Vertices[s]; k < cr.Vertices[s+1]; k++ {
			e := edgeRec{src: graph.NodeID(s), dst: cr.Edges[k]}
			if cr.Handles != nil {
				e.handle = cr.Handles[k]
			}
			switch {
			case !cr.HasWeights:
			case cr.CodecWeights():
				e.weight = string(cr.WeightBytes[cr.WeightOffsets[k]:cr.WeightOffsets[k+1]])
			default:
				w := uint64(cr.WeightSize)
				e.weight = string(cr.WeightBytes[k*w : (k+1)*w])
			}
			want = append(want, e)
		}
	}
	rd, err := src.CSR()
	if err != nil {
		t.Fatalf("snapstream CSR: %v", err)
	}
	var got []edgeRec
	batch := make([]snapstream.CSREdge, 16)
	for {
		n, err := rd.Read(batch)
		for _, e := range batch[:n] {
			got = append(got, edgeRec{src: e.Src, dst: e.Dst, handle: e.Handle, weight: string(bytes.Clone(e.Weight))})
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("snapstream CSR read: %v", err)
		}
	}
	_ = rd.Close() // read to EOF: the checksum matched
	if !slices.Equal(got, want) {
		t.Fatalf("snapstream returned %d edges, the whole-file reader %d; first difference at %d", len(got), len(want), firstDiff(got, want))
	}
	wantKeys := map[graph.NodeID]string{}
	for _, p := range full.Mapper.Pairs {
		wantKeys[p.ID] = p.Key
	}
	for _, p := range full.Mapper.RawPairs {
		k, _, err := txn.NewStringCodec().Decode(p.Key)
		if err != nil {
			t.Fatalf("decode mapper key of node %d: %v", p.ID, err)
		}
		wantKeys[p.ID] = k
	}
	if gotKeys := readMapper(t, src); !maps.Equal(gotKeys, wantKeys) {
		t.Fatalf("snapstream mapper holds %d records, the whole-file reader %d, and they differ", len(gotKeys), len(wantKeys))
	}
	tr, err := src.Tombstones()
	if err != nil {
		t.Fatalf("snapstream tombstones: %v", err)
	}
	var dead []graph.NodeID
	ids := make([]graph.NodeID, 16)
	for {
		n, err := tr.Read(ids)
		dead = append(dead, ids[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("snapstream tombstones read: %v", err)
		}
	}
	_ = tr.Close() // read to EOF: the checksum matched
	if !slices.Equal(dead, full.Tombstones.IDs) && (len(dead) != 0 || len(full.Tombstones.IDs) != 0) {
		t.Fatalf("snapstream tombstones %v, the whole-file reader %v", dead, full.Tombstones.IDs)
	}
}

// firstDiff returns the first index at which a and b differ.
func firstDiff(a, b []edgeRec) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}
