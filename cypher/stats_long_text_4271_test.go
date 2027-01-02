package cypher

// stats_long_text_4271_test.go — a range over texts of which a refresh does not read the long ones (rmp #4271).
//
// Layer: short.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStatsRange_CountsLongTexts has 1,000 nodes, of which 600 have a long text in s, and 50 no text in t and the others a short one. The
// intervals hold the number of nodes, also when the statistics come from the store; that of t is the same as before.
func TestStatsRange_CountsLongTexts(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	on, off := NewEngine(g), NewEngineWithOptions(g, EngineOptions{DisableJoinReorder: true})
	runWrite(t, on, `UNWIND range(0, 1999) AS i CREATE (:O {k: i % 30})`)
	res, err := on.RunInTxAny(context.Background(), `UNWIND range(0, 999) AS i CREATE (:I {i: i, half: CASE WHEN i < 500 THEN i END, s: CASE WHEN i < 600 THEN $long ELSE 'a' + toString(i) END, t: CASE WHEN i < 50 THEN null ELSE 't' + toString(i) END})`,
		map[string]any{"long": strings.Repeat("b", 2_000)})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	refreshStats(t, on)
	const ofBuckets = 1_000.0 / statsHistogramBuckets
	holds := func(e *Engine, prop, bound string, op stats.Op, want int, atMost float64) {
		t.Helper()
		got, absErr := statsRangeEstimate(liveResolver(t, e), "I", prop, op, expr.StringValue(bound))
		if rowsErr := absErr * 1_000; got.source != estStats || float64(want) < got.rows-rowsErr-1e-6 || float64(want) > got.rows+rowsErr+1e-6 || rowsErr > atMost+1e-6 {
			t.Errorf("%s %v %q: %+v with an error of %g, the store has %d; the error should be at most %g", prop, op, bound, got, rowsErr, want, atMost)
		}
	}
	holds(on, "s", "b", stats.OpGe, 600, 600+ofBuckets)
	holds(on, "s", "b", stats.OpLt, 400, 600+ofBuckets)
	holds(on, "t", "t", stats.OpGe, 950, ofBuckets) // no long text: the error is that of the buckets, as before
	numbers := func(e *Engine, prop string) {
		t.Helper()
		if got, absErr := statsRangeEstimate(liveResolver(t, e), "I", prop, stats.OpLt, expr.IntegerValue(100)); got.source != estStats || absErr*1_000 > ofBuckets+1e-6 {
			t.Errorf("%s: %+v with an error of %g, want that of the buckets, %g: no number is long", prop, got, absErr*1_000, ofBuckets)
		}
	}
	numbers(on, "i")
	// Another engine over the store reads the bundles back, which do not say how many texts were long.
	other := NewEngine(g)
	holds(other, "s", "b", stats.OpGe, 600, 600+ofBuckets)
	holds(other, "t", "t", stats.OpGe, 950, 50+ofBuckets)
	numbers(other, "half") // although half of the nodes have no value

	// The exchange rested on a count of 0.
	const q = `MATCH (o:O {k: 5}), (i:I) WHERE i.s >= 'b' RETURN count(*) AS n, sum(i.i) AS s`
	before := joinReorderBuildCount.Load()
	got := drainRows(t, on, q)
	if joinReorderBuildCount.Load() != before {
		t.Error("600 rows drive in place of 67")
	}
	if want := drainRows(t, off, q); !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	// Without long texts such a range still drives.
	before = joinReorderBuildCount.Load()
	_ = drainRows(t, on, `MATCH (o:O {k: 5}), (i:I) WHERE i.t >= 't999' RETURN count(*) AS n`)
	if joinReorderBuildCount.Load() == before {
		t.Error("a range without long texts no longer drives")
	}
}
