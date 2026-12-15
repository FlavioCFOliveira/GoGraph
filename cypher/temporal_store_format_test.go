package cypher_test

// temporal_store_format_test.go — rmp #3186 at the durable store.
//
// Before rmp #3186 a temporal property was a PropString tagged by its first
// byte, so a string with such a byte read back as a temporal. Since then a
// temporal is a PropTemporal, and the WAL (frame version 3), properties.bin
// (version 2) and edgehandles.bin (version 3) say so; rmp #2048 bumped them to 4,
// 3 and 4 for the PropPoint kind, with the same meaning for temporals. These tests prove the two
// directions of the compatibility rule end to end, through legacystore.Open:
//
//   - a store written by an earlier release — WAL frames of version 2, or a
//     snapshot whose properties.bin is version 1 and edgehandles.bin version 2 —
//     recovers its tagged temporals AS temporals, keeps a tagged string that does
//     not parse as a string, and the next checkpoint rewrites it in the new
//     format;
//   - a store written by this release keeps a tagged string a string.
//
// The old-format fixtures are made by writing the same bytes an earlier release
// wrote — a tagged PropString — and rewriting only the version fields (and the
// CRCs they are covered by), so the payloads are exactly the old encoding.

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type tsfStore struct {
	o   *legacystore.Opened[string, float64]
	eng *cypher.Engine
}

func tsfOpen(t *testing.T, dir string) tsfStore {
	t.Helper()
	o, err := legacystore.Open(dir, legacyOptions())
	if err != nil {
		t.Fatalf("legacystore.Open: %v", err)
	}
	return tsfStore{o: o, eng: legacyEngine(o)}
}

func (s tsfStore) close(t *testing.T) {
	t.Helper()
	if err := s.o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
		t.Fatalf("Close: %v", err)
	}
}

func (s tsfStore) checkpoint(t *testing.T, dir string) {
	t.Helper()
	var unused sync.Mutex
	cp := checkpoint.New(checkpoint.Config{Dir: dir}, s.o.Graph(), s.o.WAL(), &unused,
		checkpoint.WithCommitSerialiser[string, float64](s.o.Store().RunUnderCommitLock),
		checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec()),
		checkpoint.WithWeightCodec[string, float64](txn.NewFloat64WeightCodec()),
		checkpoint.WithConstraintSpecs[string, float64](s.eng.ConstraintSpecsForSnapshot),
		checkpoint.WithIndexSpecs[string, float64](s.eng.IndexSpecsForSnapshot))
	if err := cp.RunCheckpoint(); err != nil {
		t.Fatalf("RunCheckpoint: %v", err)
	}
}

// tsfWrite writes the fixture: a tagged date string, a tagged string that does
// not parse, and a relationship property holding a tagged local time — each as a
// STRING, the bytes an earlier release stored for a temporal.
func tsfWrite(t *testing.T, s tsfStore) {
	t.Helper()
	res, err := s.eng.RunInTxAny(context.Background(),
		`CREATE (:N {k: 'date', v: $a}), (:N {k: 'bad', v: $b}), (:N {k: 'x'})-[:R {w: $c}]->(:N {k: 'y'})`,
		map[string]any{"a": "\x012020-01-02", "b": "\x01not-a-date", "c": "\x0412:30"})
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("fixture: %v", err)
	}
}

// tsfRead returns the date property, the unparseable one and the relationship's.
func tsfRead(t *testing.T, s tsfStore) (date, bad, rel expr.Value) {
	t.Helper()
	one := func(q string) expr.Value {
		res, err := s.eng.RunAny(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer func() { _ = res.Close() }() // read-only
		if !res.Next() {
			t.Fatalf("%s: no row (%v)", q, res.Err())
		}
		return res.ValueAt(0)
	}
	return one(`MATCH (n:N {k: 'date'}) RETURN n.v`), one(`MATCH (n:N {k: 'bad'}) RETURN n.v`), one(`MATCH ()-[r:R]->() RETURN r.w`)
}

func assertConverted(t *testing.T, s tsfStore, what string) {
	t.Helper()
	date, bad, rel := tsfRead(t, s)
	if date != expr.NewDate(2020, 1, 2) {
		t.Errorf("%s: tagged date reads back as %#v, want the Date 2020-01-02", what, date)
	}
	if bad != expr.StringValue("\x01not-a-date") {
		t.Errorf("%s: unparseable tagged string reads back as %#v, want it unchanged", what, bad)
	}
	if rel != expr.NewLocalTime(12, 30, 0, 0) {
		t.Errorf("%s: tagged relationship local time reads back as %#v, want 12:30", what, rel)
	}
}

// fileVersion reports the uint32 format version at bytes [4,8) of a snapshot
// component, or 0 when the component is absent.
func fileVersion(t *testing.T, dir, name string) uint32 {
	t.Helper()
	path := findFile(t, dir, name)
	if path == "" {
		return 0
	}
	b, err := os.ReadFile(path) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	return binary.LittleEndian.Uint32(b[4:8])
}

func findFile(t *testing.T, dir, name string) string {
	t.Helper()
	var found string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == name {
			found = p
		}
		return nil
	})
	return found
}

// setFileVersion rewrites the format version of a published snapshot component
// and re-stamps its manifest entry, so the image is internally consistent.
func setFileVersion(t *testing.T, dir, name string, version uint32) {
	t.Helper()
	path := findFile(t, dir, name)
	if path == "" {
		t.Fatalf("no %s under %s", name, dir)
	}
	b, err := os.ReadFile(path) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(b[4:8], version)
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: a test-owned path under t.TempDir()
		t.Fatal(err)
	}
	mPath := filepath.Join(filepath.Dir(path), "manifest.json")
	m, err := snapshot.ReadManifestFile(mPath)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	for i := range m.Files {
		if m.Files[i].Name == name {
			m.Files[i].CRC32C = crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli))
		}
	}
	f, err := os.OpenFile(mPath, os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.WriteManifest(f, m); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestTemporalStore_LegacyWALRecovers replays a log of version-2 frames whose
// temporals are tagged strings.
func TestTemporalStore_LegacyWALRecovers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := tsfOpen(t, dir)
	tsfWrite(t, s)
	s.close(t)
	rewritten := 0
	if err := waltest.RewriteFrames(filepath.Join(dir, "wal"), func(_ int, f *wal.Frame) bool {
		f.Version = wal.PositionedVersion
		rewritten++
		return true
	}); err != nil {
		t.Fatalf("RewriteFrames: %v", err)
	}
	if rewritten == 0 {
		t.Fatal("the fixture wrote no WAL frame")
	}

	s = tsfOpen(t, dir)
	if s.o.Recovery().WALOps == 0 {
		t.Fatal("recovery replayed no WAL op: the fixture did not exercise the legacy frames")
	}
	assertConverted(t, s, "legacy WAL")

	// The next checkpoint rewrites the converted values in the new format.
	s.checkpoint(t, dir)
	s.close(t)
	if v := fileVersion(t, dir, snapshot.PropertiesFile); v != 3 {
		t.Fatalf("properties.bin after the checkpoint is version %d, want 3", v)
	}
	s = tsfOpen(t, dir)
	defer s.close(t)
	assertConverted(t, s, "after the rewriting checkpoint")
}

// TestTemporalStore_LegacySnapshotRecovers restores a snapshot whose
// properties.bin is version 1 and whose edgehandles.bin is version 2: both
// written before rmp #3186, their temporals tagged strings.
func TestTemporalStore_LegacySnapshotRecovers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := tsfOpen(t, dir)
	tsfWrite(t, s)
	s.checkpoint(t, dir)
	s.close(t)
	setFileVersion(t, dir, snapshot.PropertiesFile, 1)
	// The relationship's property is per-handle, so it lives in edgehandles.bin:
	// that component's legacy reader is exercised too. Version 2 has the row
	// layout, so the file is rewritten in it, not merely re-stamped (rmp #3153).
	rewriteEdgeHandlesAsV2(t, dir)

	s = tsfOpen(t, dir)
	if ops := s.o.Recovery().WALOps; ops != 0 {
		t.Fatalf("recovery replayed %d WAL ops: the values must come from the snapshot", ops)
	}
	assertConverted(t, s, "legacy snapshot")
	s.checkpoint(t, dir)
	s.close(t)
	if v := fileVersion(t, dir, snapshot.PropertiesFile); v != 3 {
		t.Fatalf("properties.bin after the checkpoint is version %d, want 3", v)
	}
	if v := fileVersion(t, dir, snapshot.EdgeHandlesFile); v != 5 {
		t.Fatalf("edgehandles.bin after the checkpoint is version %d, want 5", v)
	}
	s = tsfOpen(t, dir)
	defer s.close(t)
	assertConverted(t, s, "after the rewriting checkpoint")
}

// TestTemporalStore_CurrentFormatKeepsStrings is the other direction: in a store
// written by this release a tagged string is a string, through the WAL and
// through the snapshot.
func TestTemporalStore_CurrentFormatKeepsStrings(t *testing.T) {
	t.Parallel()
	for _, viaSnapshot := range []bool{false, true} {
		dir := t.TempDir()
		s := tsfOpen(t, dir)
		tsfWrite(t, s)
		if viaSnapshot {
			s.checkpoint(t, dir)
		}
		s.close(t)
		s = tsfOpen(t, dir)
		date, bad, rel := tsfRead(t, s)
		if date != expr.StringValue("\x012020-01-02") || bad != expr.StringValue("\x01not-a-date") || rel != expr.StringValue("\x0412:30") {
			t.Errorf("snapshot=%v: tagged strings read back as %#v, %#v, %#v; want the strings", viaSnapshot, date, bad, rel)
		}
		s.close(t)
	}
}

// TestTemporalStore_NativeTemporalsSurvive writes every temporal kind, a list of
// them and a relationship temporal through Cypher, and proves the new kind
// round-trips through the WAL (frame version 4 since rmp #2048) and through the
// snapshot (properties.bin version 3, edgehandles.bin version 4).
func TestTemporalStore_NativeTemporalsSurvive(t *testing.T) {
	t.Parallel()
	const q = `RETURN n.d AS d, n.lt AS lt, n.t AS t, n.ldt AS ldt, n.dt AS dt, n.dur AS dur, n.l AS l, r.w AS w`
	for _, viaSnapshot := range []bool{false, true} {
		dir := t.TempDir()
		s := tsfOpen(t, dir)
		res, err := s.eng.RunInTxAny(context.Background(), `CREATE (n:T {
			d: date('2020-01-02'), lt: localtime('12:30:45.5'), t: time('12:30+02:00'),
			ldt: localdatetime('+12336-01-21T00:48'), dt: datetime('2024-07-01T09:00[Europe/Lisbon]'),
			dur: duration('P1Y2M-3DT4.5S'), l: [date('2020-01-02'), date('1969-12-31')]
		})-[:R {w: datetime('2024-01-01T00:00-05:30')}]->(:T)`, nil)
		if err != nil {
			t.Fatalf("CREATE: %v", err)
		}
		_ = res.Close()
		read := func(s tsfStore) []string {
			res, err := s.eng.RunAny(context.Background(), `MATCH (n:T)-[r:R]->() `+q, nil)
			if err != nil {
				t.Fatalf("MATCH: %v", err)
			}
			defer func() { _ = res.Close() }() // read-only
			if !res.Next() {
				t.Fatalf("no row (%v)", res.Err())
			}
			out := make([]string, 0, len(res.Columns()))
			for i := range res.Columns() {
				v := res.ValueAt(i)
				out = append(out, v.Kind().String()+" "+v.String())
			}
			return out
		}
		before := read(s)
		if viaSnapshot {
			s.checkpoint(t, dir)
		}
		s.close(t)
		s = tsfOpen(t, dir)
		after := read(s)
		s.close(t)
		for i := range before {
			if before[i] != after[i] {
				t.Errorf("snapshot=%v column %d: %q before reopen, %q after", viaSnapshot, i, before[i], after[i])
			}
		}
		if viaSnapshot {
			if v := fileVersion(t, dir, snapshot.PropertiesFile); v != 3 {
				t.Errorf("properties.bin version %d, want 3", v)
			}
		}
	}
}
