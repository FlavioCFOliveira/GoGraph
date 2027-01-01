package cypher

// stats_range_sample_4269_test.go — the error of a range on the statistics of a sample of pages (rmp #4269).
//
// Layer: short.

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStatsRange_SampleErrorHoldsTheCount asks for ranges over values that lie together (y), over values that are all
// different (x) and over texts of which some are too long to be read (l), from samples of several sizes, and holds each
// estimate with its error against the number of nodes.
func TestStatsRange_SampleErrorHoldsTheCount(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const nodes = 10_000
	on, _, _ := sampledEngine4153(t, nodes, 10, 40, `MATCH (a:A) SET a.w = a.x % 7`)
	long := strings.Repeat("b", 3_000)
	res, err := on.RunInTxAny(context.Background(), `MATCH (a:A) WHERE a.x % 20 < 3 SET a.l = CASE WHEN a.x % 20 = 0 THEN 'a' ELSE $long END`, map[string]any{"long": long})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	below := func(n, each int) int { return min(n*each, nodes) }
	asked, missed := 0, 0
	check := func(what string, op stats.Op, bound expr.Value, want int) {
		t.Helper()
		src := liveResolver(t, on)
		got, absErr := statsRangeEstimate(src, "A", what, op, bound)
		if got.source != estStats {
			t.Fatalf("%s: source %v, want an estimate with an interval", what, got.source)
		}
		asked++
		if e := absErr * nodes; float64(want) < got.rows-e-1e-6 || float64(want) > got.rows+e+1e-6 {
			missed++
			if missed <= 3 {
				t.Logf("%s, operator %v, bound %v: %g with an error of %g, the store has %d", what, op, bound, got.rows, e, want)
			}
		}
	}
	for range 8 {
		runWrite(t, on, `MERGE (c:C) SET c.n = coalesce(c.n, 0) + 1`) // another snapshot, another sample
		sample4153(t, on, 3+r.IntN(40))
		for y := 1; y < 79; y += 3 {
			check("y", stats.OpLt, expr.IntegerValue(y), below(y, 127))
			check("y", stats.OpGe, expr.IntegerValue(y), nodes-below(y, 127))
		}
		for range 20 {
			x := r.IntN(nodes)
			check("x", stats.OpLt, expr.IntegerValue(x), x)
			check("x", stats.OpGt, expr.IntegerValue(x), nodes-x-1)
		}
		check("w", stats.OpLe, expr.IntegerValue(2), 4_287)
		check("l", stats.OpGe, expr.StringValue("b"), 1_000)
	}
	// At least 95 of 100 are to hold. The error is on the safe side, so all do.
	if missed > 0 {
		t.Errorf("%d of %d intervals do not hold the number of nodes", missed, asked)
	}
}

// TestStatsRange_Bound takes the number of nodes of the sample at the ends of what the histogram says of it, and the long
// values, which it does not hold, at the upper one.
func TestStatsRange_Bound(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		factor      float64
		skipped     int64
		least, most float64 // nodes of the sample, for a share of 0.25 ± 0.05 of 26,000
	}{
		{2.6, 0, 5_200 / 3.1, 7_800 / 2.1},
		{2.6, 40, 5_200 / 3.1, 7_800/2.1 + 40},
		{1, 0, 5_200, 7_800},
	} {
		col := sampledColumn{pages: 100, total: 260, factor: tc.factor, skipped: tc.skipped}
		wantLow, _ := col.sampleBound(tc.least, 127)
		_, wantHigh := col.sampleBound(tc.most, 127)
		if low, high := col.rangeBound(0.25, 0.05, 26_000); math.Abs(low-wantLow) > 1e-6 || math.Abs(high-wantHigh) > 1e-6 || low == 0 && tc.factor == 1 {
			t.Errorf("factor %g, %d long values: [%g, %g], want [%g, %g]", tc.factor, tc.skipped, low, high, wantLow, wantHigh)
		}
	}
}

// TestStatsRange_UnknownSampleDrivesNoPlan: a bundle that was read back from the store knows that it comes from a sample, but
// not from which.
func TestStatsRange_UnknownSampleDrivesNoPlan(t *testing.T) {
	testfw.Begin(t)
	on, _, _ := sampledEngine4153(t, 10_000, 10, 40)
	ask := func() estimate {
		e, _ := statsRangeEstimate(liveResolver(t, on), "A", "x", stats.OpLt, expr.IntegerValue(3))
		return e
	}
	if e := ask(); e.source != estStats {
		t.Fatalf("with the sample: %+v", e)
	}
	on.statsSamples.Store(nil)
	if e := ask(); e.source != estHeuristic {
		t.Errorf("without the sample: %+v, want a heuristic", e)
	}
}
