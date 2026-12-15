package cypher_test

// temporal_store_format_test.go — rmp #3186 at the durable store.
//
// Before rmp #3186 a temporal property was a PropString tagged by its first
// byte, so a string with such a byte read back as a temporal. Since then a
// temporal is its own property kind. These tests prove, end to end through
// the paged store (store.OpenCtx), that a tagged string stays a string and
// that every native temporal kind round-trips, both through a clean close and
// reopen (the data files) and through a crash (WAL recovery).
//
// The tests of the legacy snapshot + WAL formats (a store written by an
// earlier release recovering its tagged temporals as temporals) were removed
// with the legacy store (rmp #3532, D645): store.OpenCtx refuses that format,
// and cmd/gograph-migrate owns its conversion.

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

type tsfStore struct {
	o   *store.Opened[string, float64]
	eng *cypher.Engine
}

// tsfOpen opens (creating or recovering) the paged store in dir.
func tsfOpen(t *testing.T, dir string) tsfStore {
	t.Helper()
	o, eng := portDOpen(t, dir)
	return tsfStore{o: o, eng: eng}
}

func (s tsfStore) close(t *testing.T) {
	t.Helper()
	portDClose(t, s.o, s.eng)
}

// checkpoint runs one checkpoint of the store; dir is unused and kept for the
// callers' signature.
func (s tsfStore) checkpoint(t *testing.T, _ string) {
	t.Helper()
	portDCheckpoint(t, s.o)
}

// tsfFixtures are the write statements a crashing child runs, by name.
var tsfFixtures = map[string]struct {
	q      string
	params map[string]any
}{
	"tagged": {
		`CREATE (:N {k: 'date', v: $a}), (:N {k: 'bad', v: $b}), (:N {k: 'x'})-[:R {w: $c}]->(:N {k: 'y'})`,
		map[string]any{"a": "\x012020-01-02", "b": "\x01not-a-date", "c": "\x0412:30"},
	},
	"native": {`CREATE (n:T {
			d: date('2020-01-02'), lt: localtime('12:30:45.5'), t: time('12:30+02:00'),
			ldt: localdatetime('+12336-01-21T00:48'), dt: datetime('2024-07-01T09:00[Europe/Lisbon]'),
			dur: duration('P1Y2M-3DT4.5S'), l: [date('2020-01-02'), date('1969-12-31')]
		})-[:R {w: datetime('2024-01-01T00:00-05:30')}]->(:T)`, nil},
}

// tsfRunFixture runs the named fixture on eng and commits it.
func tsfRunFixture(eng *cypher.Engine, name string) error {
	f := tsfFixtures[name]
	res, err := eng.RunInTxAny(context.Background(), f.q, f.params)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close()
		return err
	}
	return res.Close()
}

func init() {
	// The crash child: args are the store directory and a fixture name. It
	// commits the fixture and exits WITHOUT closing the store, so no final
	// checkpoint runs and the parent's open recovers the commit from the WAL.
	subproc.Register("cypher-tsf-commit-and-crash", func(args []string) int {
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "cypher-tsf-commit-and-crash: want dir and fixture")
			return 1
		}
		_, eng, err := portDOpenErr(args[0])
		if err == nil {
			err = tsfRunFixture(eng, args[1])
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "cypher-tsf-commit-and-crash: %v\n", err)
			return 1
		}
		return 0
	})
}

// tsfCrashWrite commits the named fixture in a child process that exits
// without closing the store in dir, then reopens dir, checks that recovery
// replayed a commit, and returns the recovered store.
func tsfCrashWrite(t *testing.T, dir, fixture string) tsfStore {
	t.Helper()
	if _, stderr, err := subproc.Run(t, "cypher-tsf-commit-and-crash", dir, fixture); err != nil {
		t.Fatalf("crash child: %v\nstderr: %s", err, stderr)
	}
	s := tsfOpen(t, dir)
	if rec := s.o.PagedRecovery(); rec == nil || rec.Stats.Commits == 0 {
		s.close(t)
		t.Fatal("recovery replayed no commit: the fixture did not exercise the WAL")
	}
	return s
}

// tsfWrite writes the fixture: a tagged date string, a tagged string that does
// not parse, and a relationship property holding a tagged local time — each as a
// STRING, the bytes an earlier release stored for a temporal.
func tsfWrite(t *testing.T, s tsfStore) {
	t.Helper()
	if err := tsfRunFixture(s.eng, "tagged"); err != nil {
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

// TestTemporalStore_CurrentFormatKeepsStrings: in a store written by this
// release a tagged string is a string, after a clean reopen (data files) and
// after a crash (WAL recovery).
func TestTemporalStore_CurrentFormatKeepsStrings(t *testing.T) {
	t.Parallel()
	for _, crash := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "store")
		var s tsfStore
		if crash {
			s = tsfCrashWrite(t, dir, "tagged")
		} else {
			s = tsfOpen(t, dir)
			tsfWrite(t, s)
			s.close(t)
			s = tsfOpen(t, dir)
		}
		date, bad, rel := tsfRead(t, s)
		if date != expr.StringValue("\x012020-01-02") || bad != expr.StringValue("\x01not-a-date") || rel != expr.StringValue("\x0412:30") {
			t.Errorf("crash=%v: tagged strings read back as %#v, %#v, %#v; want the strings", crash, date, bad, rel)
		}
		s.close(t)
	}
}

// TestTemporalStore_NativeTemporalsSurvive writes every temporal kind, a list of
// them and a relationship temporal through Cypher, and proves they round-trip
// through a clean reopen (data files) and through a crash (WAL recovery): the
// values read back equal those an engine that wrote them reads.
func TestTemporalStore_NativeTemporalsSurvive(t *testing.T) {
	t.Parallel()
	const q = `MATCH (n:T)-[r:R]->() RETURN n.d AS d, n.lt AS lt, n.t AS t, n.ldt AS ldt, n.dt AS dt, n.dur AS dur, n.l AS l, r.w AS w`
	read := func(s tsfStore) []string {
		res, err := s.eng.RunAny(context.Background(), q, nil)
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
	dir := filepath.Join(t.TempDir(), "store")
	s := tsfOpen(t, dir)
	if err := tsfRunFixture(s.eng, "native"); err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	before := read(s)
	s.close(t)
	for _, crash := range []bool{false, true} {
		if crash {
			s = tsfCrashWrite(t, filepath.Join(t.TempDir(), "store"), "native")
		} else {
			s = tsfOpen(t, dir)
		}
		after := read(s)
		s.close(t)
		for i := range before {
			if before[i] != after[i] {
				t.Errorf("crash=%v column %d: %q as written, %q after reopen", crash, i, before[i], after[i])
			}
		}
	}
}
