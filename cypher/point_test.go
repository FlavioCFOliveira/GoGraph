package cypher_test

// point_test.go — the POINT type end to end through the engine and the durable
// store (rmp #2048). The expected semantics are those docs/cypher.md §"Spatial
// values: POINT" records from the Neo4j Cypher 5 manual.

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// pointRows runs q on eng and returns every row rendered as "<kind> <value>"
// cells, so a test compares the kind and the value at once.
func pointRows(t *testing.T, eng *cypher.Engine, q string) [][]string {
	t.Helper()
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }() // read-only
	var out [][]string
	for res.Next() {
		row := make([]string, len(res.Columns()))
		for i := range row {
			v := res.ValueAt(i)
			row[i] = v.Kind().String() + " " + v.String()
		}
		out = append(out, row)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

func newPointEngine() *cypher.Engine {
	return cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
}

// TestPoint_Semantics pins the openCypher-unspecified semantics settled from the
// Neo4j Cypher 5 manual: construction defaults, components, equality across
// CRSs, < on points, and the manual's own distance and bounding-box examples.
func TestPoint_Semantics(t *testing.T) {
	t.Parallel()
	eng := newPointEngine()
	cases := []struct{ q, want string }{
		// Construction (manual, point() examples 1, 2, 4, 5, 6, 7).
		{`RETURN point({longitude: 56.7, latitude: 12.78})`, "Point point({srid:4326, x:56.7, y:12.78})"},
		{`RETURN point({x: 2.3, y: 4.5, crs: 'WGS-84'})`, "Point point({srid:4326, x:2.3, y:4.5})"},
		{`RETURN point({longitude: 56.7, latitude: 12.78, height: 8})`, "Point point({srid:4979, x:56.7, y:12.78, z:8.0})"},
		{`RETURN point({x: 2.3, y: 4.5})`, "Point point({srid:7203, x:2.3, y:4.5})"},
		{`RETURN point({x: 2.3, y: 4.5, z: 2})`, "Point point({srid:9157, x:2.3, y:4.5, z:2.0})"},
		{`RETURN point(null)`, "Null null"},
		{`RETURN point({x: null, y: 1})`, "Null null"},
		// Components (manual, spatial values).
		{`WITH point({x: 3, y: 4}) AS p RETURN p.crs`, `String "cartesian"`},
		{`WITH point({latitude: 3, longitude: 4, height: 4321}) AS p RETURN p.latitude`, "Float 3"},
		{`WITH point({latitude: 3, longitude: 4, height: 4321}) AS p RETURN p.height`, "Float 4321"},
		{`WITH point({latitude: 3, longitude: 4, height: 4321}) AS p RETURN p.srid`, "Integer 4979"},
		{`WITH point({x: 3, y: 4}) AS p RETURN p.z`, "Null null"},
		// Equality: same SRID and coordinates; never across CRSs.
		{`RETURN point({x: 1, y: 2}) = point({x: 1.0, y: 2.0})`, "Bool true"},
		{`RETURN point({x: 1, y: 2}) = point({x: 1, y: 2, crs: 'wgs-84'})`, "Bool false"},
		{`RETURN point({x: 1, y: 2}) <> point({x: 1, y: 3})`, "Bool true"},
		// Ordering operators on points return null.
		{`RETURN point({x: 1, y: 2}) < point({x: 3, y: 4})`, "Null null"},
		{`RETURN point({x: 1, y: 2}) >= point({x: 1, y: 2})`, "Null null"},
		// Distance (manual examples 8, 9, 10, 11).
		{`RETURN point.distance(point({x: 2.3, y: 4.5, crs: 'cartesian'}), point({x: 1.1, y: 5.4, crs: 'cartesian'}))`, "Float 1.5"},
		{`RETURN round(point.distance(point({longitude: 12.564590, latitude: 55.672874}), point({longitude: 12.994341, latitude: 55.611784})))`, "Float 27842"},
		{`RETURN point.distance(null, point({longitude: 56.7, latitude: 12.78}))`, "Null null"},
		{`RETURN point.distance(point({x: 1, y: 1}), point({x: 1, y: 1, z: 1}))`, "Null null"},
		{`RETURN distance(point({x: 0, y: 0}), point({x: 3, y: 4}))`, "Float 5"},
		// Bounding box (manual examples 12, 14, 15) plus the empty latitude range
		// and a cross-CRS argument.
		{`RETURN point.withinBBox(point({x: 5, y: 5, crs: 'cartesian'}), point({x: 0, y: 0, crs: 'cartesian'}), point({x: 10, y: 10, crs: 'cartesian'}))`, "Bool true"},
		{`RETURN point.withinBBox(point({longitude: 180, latitude: 55.66}), point({longitude: 179, latitude: 55.66}), point({longitude: -179, latitude: 55.70}))`, "Bool true"},
		{`RETURN point.withinBBox(null, point({longitude: 56.7, latitude: 12.78}), point({longitude: 57.0, latitude: 13.0}))`, "Null null"},
		{`RETURN point.withinBBox(point({longitude: 0, latitude: 0}), point({longitude: -1, latitude: 1}), point({longitude: 1, latitude: -1}))`, "Bool false"},
		{`RETURN point.withinBBox(point({x: 0, y: 0}), point({x: -1, y: -1, crs: 'wgs-84'}), point({x: 1, y: 1, crs: 'wgs-84'}))`, "Null null"},
		{`RETURN point.withinBBox(point({x: 10, y: 0}), point({x: 0, y: 0}), point({x: 10, y: 10}))`, "Bool true"},
	}
	for _, tc := range cases {
		rows := pointRows(t, eng, tc.q)
		if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != tc.want {
			t.Errorf("%s = %v, want %q", tc.q, rows, tc.want)
		}
	}
}

// TestPoint_DistanceWGS84_3D_ManualExample checks the manual's Example 9
// (1269.9148706779097 m). Go's math.Cos differs from the C library's in the last
// bits on some platforms, so the comparison allows a 1e-12 relative error, which
// still discriminates the Earth radius to better than a millimetre and the
// average-height rule exactly.
func TestPoint_DistanceWGS84_3D_ManualExample(t *testing.T) {
	t.Parallel()
	eng := newPointEngine()
	res, err := eng.RunAny(context.Background(), `RETURN point.distance(point({longitude: 12.78, latitude: 56.7, height: 100}), point({latitude: 56.71, longitude: 12.79, height: 100}))`, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }() // read-only
	if !res.Next() {
		t.Fatalf("no row (%v)", res.Err())
	}
	got, ok := res.ValueAt(0).(expr.FloatValue)
	const want = 1269.9148706779097
	if !ok || math.Abs(float64(got)-want) > want*1e-12 {
		t.Fatalf("distance = %v, want %v within 1e-12 relative", res.ValueAt(0), want)
	}
}

// TestPoint_ArgumentErrors: malformed point() maps raise an error, not a value.
func TestPoint_ArgumentErrors(t *testing.T) {
	t.Parallel()
	eng := newPointEngine()
	for _, q := range []string{
		`RETURN point({x: 1})`,
		`RETURN point({x: 'a', y: 1})`,
		`RETURN point({x: 1, y: 2, crs: 'mars'})`,
		`RETURN point({x: 1, y: 2, srid: 1234})`,
		`RETURN point({x: 1, y: 2, crs: 'cartesian', srid: 4326})`,
		`RETURN point({x: 1, y: 2, crs: 'cartesian-3d'})`,
		`RETURN point({longitude: 1, latitude: 2, crs: 'cartesian'})`,
		`RETURN point(1)`,
		`RETURN point.distance(point({x: 1, y: 1}), 1)`,
	} {
		res, err := eng.RunAny(context.Background(), q, nil)
		if err == nil {
			for res.Next() {
			}
			err = res.Err()
			_ = res.Close()
		}
		if err == nil {
			t.Errorf("%s: no error, want one", q)
		}
	}
}

// TestPoint_OrderBy: points sort after paths/lists and before temporals, by SRID
// across CRSs, then x, y, z.
func TestPoint_OrderBy(t *testing.T) {
	t.Parallel()
	eng := newPointEngine()
	rows := pointRows(t, eng, `UNWIND [
		date('2020-01-01'),
		point({x: 2, y: 1}),
		point({x: 1, y: 9}),
		point({longitude: 5, latitude: 5}),
		point({x: 1, y: 2, z: 3}),
		[1],
		point({x: 1, y: 2})
	] AS v RETURN v ORDER BY v`)
	want := []string{
		"List [1]",
		"Point point({srid:4326, x:5.0, y:5.0})",
		"Point point({srid:7203, x:1.0, y:2.0})",
		"Point point({srid:7203, x:1.0, y:9.0})",
		"Point point({srid:7203, x:2.0, y:1.0})",
		"Point point({srid:9157, x:1.0, y:2.0, z:3.0})",
		"Date 2020-01-01",
	}
	if len(rows) != len(want) {
		t.Fatalf("ORDER BY rows = %v, want %v", rows, want)
	}
	for i := range want {
		if rows[i][0] != want[i] {
			t.Errorf("row %d = %q, want %q (all: %v)", i, rows[i][0], want[i], rows)
		}
	}
}

// TestPoint_PropertyFilterWithIndex: a point property is stored and found by
// equality, with and without a property index on the key — an index that does
// not index points must not hide the match.
func TestPoint_PropertyFilterWithIndex(t *testing.T) {
	t.Parallel()
	for _, indexed := range []bool{false, true} {
		eng := newPointEngine()
		if indexed {
			runOK(t, eng, `CREATE INDEX FOR (n:Place) ON (n.loc)`)
		}
		runOK(t, eng, `CREATE (:Place {name: 'a', loc: point({x: 1, y: 2})}), (:Place {name: 'b', loc: point({x: 3, y: 4})})`)
		got := pointRows(t, eng, `MATCH (n:Place) WHERE n.loc = point({x: 3, y: 4}) RETURN n.name`)
		if len(got) != 1 || got[0][0] != `String "b"` {
			t.Errorf("indexed=%v: WHERE n.loc = point(...) = %v, want [b]", indexed, got)
		}
		got = pointRows(t, eng, `MATCH (n:Place {loc: point({x: 1, y: 2})}) RETURN n.name`)
		if len(got) != 1 || got[0][0] != `String "a"` {
			t.Errorf("indexed=%v: inline {loc: point(...)} = %v, want [a]", indexed, got)
		}
	}
}

func runOK(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	res, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// pointFixture is every CRS, a list of points and a relationship point.
const pointFixture = `CREATE (n:P {
	c2: point({x: 1.5, y: -2}), c3: point({x: 1, y: 2, z: 3}),
	g2: point({longitude: 12.994341, latitude: 55.611784}),
	g3: point({longitude: 4, latitude: 3, height: 4321}),
	l: [point({x: 1, y: 1}), point({x: 2, y: 2})]
})-[:R {w: point({x: 9, y: 9, z: 9})}]->(:P)`

const pointRead = `MATCH (n:P)-[r:R]->() RETURN n.c2, n.c3, n.g2, n.g3, n.l, r.w`

// TestPointStore_RoundTrip writes points through Cypher and proves they survive
// WAL replay and a snapshot, with the snapshot components at their new versions.
func TestPointStore_RoundTrip(t *testing.T) {
	t.Parallel()
	for _, viaSnapshot := range []bool{false, true} {
		dir := t.TempDir()
		s := tsfOpen(t, dir)
		runOK(t, s.eng, pointFixture)
		before := pointRows(t, s.eng, pointRead)
		if viaSnapshot {
			s.checkpoint(t, dir)
		}
		s.close(t)
		s = tsfOpen(t, dir)
		if !viaSnapshot && s.o.Recovery().WALOps == 0 {
			t.Fatal("recovery replayed no WAL op: the round trip did not go through the WAL")
		}
		after := pointRows(t, s.eng, pointRead)
		s.close(t)
		if len(before) != 1 || len(after) != 1 {
			t.Fatalf("snapshot=%v: rows before %v, after %v", viaSnapshot, before, after)
		}
		for i := range before[0] {
			if before[0][i] != after[0][i] {
				t.Errorf("snapshot=%v column %d: %q before reopen, %q after", viaSnapshot, i, before[0][i], after[0][i])
			}
		}
		if before[0][0] != "Point point({srid:7203, x:1.5, y:-2.0})" {
			t.Errorf("c2 = %q", before[0][0])
		}
		if viaSnapshot {
			if v := fileVersion(t, dir, snapshot.PropertiesFile); v != 3 {
				t.Errorf("properties.bin version %d, want 3", v)
			}
			if v := fileVersion(t, dir, snapshot.EdgeHandlesFile); v != 4 {
				t.Errorf("edgehandles.bin version %d, want 4", v)
			}
		}
	}
}

// TestPointStore_PreviousVersionsStillRead: a WAL of version-3 frames and a
// snapshot with properties.bin version 2 and edgehandles.bin version 3 — what the
// release before rmp #2048 wrote, which holds no point — are still read.
func TestPointStore_PreviousVersionsStillRead(t *testing.T) {
	t.Parallel()
	const q = `CREATE (:V {d: date('2020-01-02'), s: 'x'})-[:R {w: localtime('12:30')}]->(:V)`
	const read = `MATCH (n:V)-[r:R]->() RETURN n.d, n.s, r.w`
	want := []string{"Date 2020-01-02", `String "x"`, "LocalTime 12:30"}

	t.Run("wal-v3", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		s := tsfOpen(t, dir)
		runOK(t, s.eng, q)
		s.close(t)
		n := 0
		if err := waltest.RewriteFrames(filepath.Join(dir, "wal"), func(_ int, f *wal.Frame) bool {
			f.Version = 3
			n++
			return true
		}); err != nil {
			t.Fatalf("RewriteFrames: %v", err)
		}
		if n == 0 {
			t.Fatal("no WAL frame to rewrite")
		}
		s = tsfOpen(t, dir)
		defer s.close(t)
		if s.o.Recovery().WALOps == 0 {
			t.Fatal("recovery replayed no WAL op")
		}
		assertPointRow(t, pointRows(t, s.eng, read), want)
	})
	t.Run("snapshot-v2-v3", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		s := tsfOpen(t, dir)
		runOK(t, s.eng, q)
		s.checkpoint(t, dir)
		s.close(t)
		setFileVersion(t, dir, snapshot.PropertiesFile, 2)
		setFileVersion(t, dir, snapshot.EdgeHandlesFile, 3)
		s = tsfOpen(t, dir)
		defer s.close(t)
		if ops := s.o.Recovery().WALOps; ops != 0 {
			t.Fatalf("recovery replayed %d WAL ops: the values must come from the snapshot", ops)
		}
		assertPointRow(t, pointRows(t, s.eng, read), want)
	})
}

func assertPointRow(t *testing.T, rows [][]string, want []string) {
	t.Helper()
	if len(rows) != 1 || len(rows[0]) != len(want) {
		t.Fatalf("rows = %v, want one row %v", rows, want)
	}
	for i := range want {
		if rows[0][i] != want[i] {
			t.Errorf("column %d = %q, want %q", i, rows[0][i], want[i])
		}
	}
}
