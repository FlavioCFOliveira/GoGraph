package cypher

// join_reorder_seek_4268_test.go — a Cartesian product whose inner arm is found by a seek while the outer one is
// scanned and filtered (rmp #4268).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// graph4268 has nO :O, a thirtieth of them for each k, and nI :I, of which hits have x = -1.
func graph4268(tb testing.TB, nO, nI, hits int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	e := NewEngine(g)
	for _, q := range []string{
		fmt.Sprintf(`UNWIND range(0, %d) AS i CREATE (:O {k: i %% 30})`, nO-1),
		fmt.Sprintf(`UNWIND range(0, %d) AS i CREATE (:I {x: CASE WHEN i < %d THEN -1 ELSE i END})`, nI-1, hits),
	} {
		res, err := e.RunInTx(tb.Context(), q, nil)
		if err != nil {
			tb.Fatal(err)
		}
		if err := res.Close(); err != nil {
			tb.Fatal(err)
		}
	}
	return g
}

// TestJoinReorder_SeekUnderAFilteredScan asks for both forms of the condition, with each choice of indexes.
func TestJoinReorder_SeekUnderAFilteredScan(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name      string
		indexes   []string
		exchanged bool
	}{
		{"no index", nil, true},
		{"on the outer arm", []string{`CREATE INDEX FOR (o:O) ON (o.k)`}, true},
		{"on the inner arm", []string{`CREATE INDEX FOR (i:I) ON (i.x)`}, false},
		{"on another property", []string{`CREATE INDEX FOR (i:I) ON (i.y)`}, true},
	} {
		g := graph4268(t, 2_000, 4_000, 20)
		on, off := NewEngine(g), NewEngineWithOptions(g, EngineOptions{DisableJoinReorder: true})
		for _, q := range tc.indexes {
			runWrite(t, on, q)
		}
		refreshStats(t, on)
		for _, q := range []string{
			`MATCH (o:O {k: 5}), (i:I {x: -1}) RETURN count(*) AS n, sum(o.k) AS k`,
			`MATCH (o:O {k: 5}), (i:I) WHERE i.x < 0 RETURN count(*) AS n, sum(i.x) AS x`,
		} {
			before := joinReorderBuildCount.Load()
			got := drainRows(t, on, q)
			if exchanged := joinReorderBuildCount.Load() > before; exchanged != tc.exchanged {
				t.Errorf("index %s: %s exchanged %v, want %v", tc.name, q, exchanged, tc.exchanged)
			}
			if want := drainRows(t, off, q); !slices.Equal(got, want) {
				t.Errorf("index %s: %s gives %v, want %v", tc.name, q, got, want)
			}
		}
	}
	// A bare outer arm: both orders cost about the same, and the exchange stays.
	g := graph4268(t, 2_000, 4_000, 20)
	on := NewEngine(g)
	runWrite(t, on, `CREATE INDEX FOR (i:I) ON (i.x)`)
	refreshStats(t, on)
	for _, q := range []string{
		`MATCH (o:O), (i:I {x: -1}) RETURN count(*) AS n`,
		`MATCH (o:O), (i:I) WHERE i.x < 0 RETURN count(*) AS n`, // an estimate: no margin is asked for the seek
	} {
		before := joinReorderBuildCount.Load()
		_ = drainRows(t, on, q)
		if joinReorderBuildCount.Load() == before {
			t.Errorf("%s is no longer exchanged", q)
		}
	}
}

// TestReorderBeatsSeek takes each count at the end that speaks against the exchange.
func TestReorderBeatsSeek(t *testing.T) {
	testfw.Begin(t)
	exact := func(n float64) estimate { return estimate{rows: n, source: estExact} }
	arm := func(drain, rows, err, far float64) componentCost {
		c := componentCost{drain: exact(drain), rows: exact(rows), rowsErr: err, farErr: far}
		if err > 0 {
			c.rows.source = estStats
		}
		return c
	}
	for _, tc := range []struct {
		name         string
		outer, inner componentCost
		want         bool
	}{
		// k + k·drain against drain + R·k.
		{"the report: 50 + 500,000 against 15,000", arm(1e4, 100, 0, 0), arm(2e4, 50, 0, 0), false},
		{"no entry", arm(1e4, 100, 0, 0), arm(2e4, 0, 0, 0), true},
		{"one entry: 101 against 199", arm(100, 99, 0, 0), arm(1e4, 1, 0, 0), true},
		{"with an estimate the gain must be three times: 303", arm(100, 99, 0, 0), arm(1e4, 0.5, 0.5, 0), false},
		{"half an entry: 151 against 149", arm(100, 98, 0, 0), arm(1e4, 0.25, 0.25, 0), false},
		{"a tenth: 30 against 109", arm(100, 99, 0, 0), arm(1e4, 0.05, 0.05, 0), true},
		{"the same, without the assumption: 2 entries", arm(100, 99, 0, 0), arm(1e4, 0.05, 0.05, 1.95), false},
	} {
		if got := reorderBeatsSeek(tc.outer, tc.inner); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// BenchmarkJoinReorderSeekUnderFilter is the shape of the report: a filtered scan of 10,000 :O and 50 of 20,000 :I by an index.
func BenchmarkJoinReorderSeekUnderFilter(b *testing.B) {
	g := graph4268(b, 10_000, 20_000, 50)
	e := NewEngine(g)
	if _, err := e.RunInTx(b.Context(), `CREATE INDEX FOR (i:I) ON (i.x)`, nil); err != nil {
		b.Fatal(err)
	}
	refreshStats(b, e)
	b.ReportAllocs()
	for b.Loop() {
		res, err := e.Run(b.Context(), `MATCH (o:O {k: 5}), (i:I {x: -1}) RETURN count(*) AS n`, nil)
		if err != nil {
			b.Fatal(err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			b.Fatal(err)
		}
		if err := res.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
