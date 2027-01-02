package cypher

// stats_sample_bound_4153_test.go — the interval of an equality on a sample of pages, and the join order it
// decides (rmp #4153).
//
// Layer: short.

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSampleBound_HoldsAsOftenAsStated sums the exact probability of every sample for which the interval misses the number of
// nodes, for each number of pages that can hold the value: at most statsBoundRisk for each end, with no allowance.
func TestSampleBound_HoldsAsOftenAsStated(t *testing.T) {
	testfw.Begin(t)
	lnFact := func(n int) float64 { v, _ := math.Lgamma(float64(n) + 1); return v }
	lnChoose := func(n, k int) float64 { return lnFact(n) - lnFact(k) - lnFact(n-k) }
	checked := 0
	for _, tc := range []struct{ total, pages int }{{48, 1}, {48, 5}, {79, 40}, {120, 100}, {500, 8}, {1_100, 1_024}, {2_000, 100}} {
		col := sampledColumn{pages: uint64(tc.pages), total: uint64(tc.total)}
		all := lnChoose(tc.total, tc.pages)
		const each = 7 // nodes on a page that holds the value; both ends are in proportion to it
		for holding := 0; holding <= tc.total; holding++ {
			above, below := 0.0, 0.0
			for hits := max(0, tc.pages-(tc.total-holding)); hits <= min(holding, tc.pages); hits++ {
				low, high := col.sampleBound(float64(hits*each), each)
				p := math.Exp(lnChoose(holding, hits) + lnChoose(tc.total-holding, tc.pages-hits) - all)
				if k := float64(holding * each); k > high {
					above += p
				} else if k < low {
					below += p
				}
				checked++
			}
			if above > statsBoundRisk || below > statsBoundRisk {
				t.Errorf("%d of %d pages, value on %d: the interval ends below the number with %g, begins above it with %g", tc.pages, tc.total, holding, above, below)
			}
		}
	}
	t.Logf("%d samples weighed", checked)
}

// TestSampleBound_Formula pins both ends to numbers computed apart from the code. The bound is far on the safe side, so
// the test above does not see a smaller error in it.
func TestSampleBound_Formula(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		c, fullest        float64
		total, pages      uint64
		wantLow, wantHigh float64
	}{
		{0, 1, 7882, 1024, 0.000000, 56.788570},
		{1, 1, 7882, 1024, 0.000000, 71.352749},
		{100, 1, 7882, 1024, 530.339609, 1009.113516},
		{100, 5, 500, 80, 113.003786, 1136.996214},
		{2000, 127, 7882, 1024, 651.517844, 30137.544656},
		{3, 127, 48, 5, 0.000000, 9052.472035},
	} {
		col := sampledColumn{pages: tc.pages, total: tc.total}
		low, high := col.sampleBound(tc.c, tc.fullest)
		if math.Abs(low-tc.wantLow) > 1e-5 || math.Abs(high-tc.wantHigh) > 1e-5 {
			t.Errorf("%g nodes in %d of %d pages, at most %g on one: [%f, %f], want [%f, %f]", tc.c, tc.pages, tc.total, tc.fullest, low, high, tc.wantLow, tc.wantHigh)
		}
	}
}

// TestStatsAccum_KnowsItsSample feeds values page by page and asks what the accumulator keeps for the bounds.
func TestStatsAccum_KnowsItsSample(t *testing.T) {
	testfw.Begin(t)
	a := newStatsAccum()
	feed := func(page uint64, v int64, times int) {
		a.page = page
		for range times {
			a.feed(expr.IntegerValue(v))
		}
	}
	feed(0, 1, 3)
	feed(0, 2, 1)
	if a.fullest != 3 {
		t.Errorf("fullest = %d after one page, want 3", a.fullest)
	}
	feed(1, 1, 4) // seven nodes in all, on two pages
	if a.fullest != 4 {
		t.Errorf("fullest = %d, want 4: the value has 3 nodes on one page and 4 on the next", a.fullest)
	}
	feed(2, 2, 6)
	if a.fullest != 6 {
		t.Errorf("fullest = %d, want 6", a.fullest)
	}
	if got := a.mostOutside(a.finalize(1, 14).MCV, 1); got != 0 {
		t.Errorf("outside = %d with every value in the list, want 0", got)
	}
	// Values 101 to 100+statsMCVSize have ten nodes or more, so the two first ones and the last are outside.
	for i := range int64(statsMCVSize) {
		feed(uint64(3+i), 101+i, 10+int(i))
	}
	feed(99, 7, 9)
	const factor = 2.6
	a.scale(factor)
	if got := a.mostOutside(a.finalize(1, 1_000).MCV, factor); got != 10 {
		t.Errorf("outside = %d, want 10, the nodes of the last value in the list", got)
	}
}

// fixedSample4153 is a source of statistics with one bundle and its sample.
type fixedSample4153 struct {
	c   *statsCollector
	col sampledColumn
}

func (s fixedSample4153) Statistics() *statsCollector           { return s.c }
func (fixedSample4153) ResolveLabelID(string) (uint32, bool)    { return 1, true }
func (fixedSample4153) ResolvePropertyID(string) (uint32, bool) { return 1, true }
func (fixedSample4153) ResolveLabelCount(string) (int64, bool)  { return 1_000_000, true }
func (s fixedSample4153) sampledColumn(*stats.Stats[expr.Value]) (sampledColumn, bool) {
	return s.col, true
}

// TestStatsSampledEquality_Ends has a value that the sample saw 500 times and one that it did not see, where a value outside
// the list may have 400 nodes.
func TestStatsSampledEquality_Ends(t *testing.T) {
	testfw.Begin(t)
	seen, unseen := expr.IntegerValue(1), expr.IntegerValue(2)
	col := sampledColumn{pages: 1_024, total: 7_882, factor: 7.7, fullest: 3, outside: 400}
	mcv := stats.BuildTopK([]stats.MCVEntry[expr.Value]{{Value: seen, Hash: expr.EquivalentHash(seen), Count: 3_850}}, 1)
	src := fixedSample4153{c: stats.NewCollector[expr.Value](), col: col}
	ends := col.sampleBound
	for _, n := range []float64{1_000_000, 20_000} { // the second is below the far end
		src.c.Publish(map[stats.Key]*stats.Stats[expr.Value]{{Label: 1, Prop: 1}: stats.NewStats(stats.Input[expr.Value]{
			NDV: stats.NewHLL(), MCV: mcv, LabelCount: int64(n), Buckets: statsHistogramBuckets, Sampled: true,
		})})
		pop := labelPopulation{n: n, known: true}
		got, ok := statsSampledEquality(src, "A", "x", seen, pop)
		low, high := ends(500, 3)
		lowest, highest := ends(500, 127)
		if want := (sampledRows{low: low, high: min(high, n), lowest: lowest, highest: min(highest, n)}); !ok || got != want {
			t.Errorf("seen, %g nodes: %+v (%v), want %+v", n, got, ok, want)
		}
		if low == 0 {
			t.Fatal("the lower end is 0, so the fixture does not show it")
		}
		got, ok = statsSampledEquality(src, "A", "x", unseen, pop)
		_, high = ends(400, 3)
		_, highest = ends(400, 127)
		if want := (sampledRows{high: min(high, n), highest: min(highest, n)}); !ok || got != want {
			t.Errorf("unseen, %g nodes: %+v (%v), want %+v", n, got, ok, want)
		}
	}
}

// sampledEngine4153 makes an engine whose statistics come from a part of the pages. Every :A has an x of its own, and a y
// that the 127 nodes made with it share. There are as many :B as arms need, each with a z of its own.
// more are statements run before the refresh.
func sampledEngine4153(t *testing.T, as, bs, maxPages int, more ...string) (on, off *Engine, rep pagedStatsReport) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	on, off = NewEngine(g), NewEngineWithOptions(g, EngineOptions{DisableJoinReorder: true})
	runWrite(t, on, fmt.Sprintf(`UNWIND range(0, %d) AS i CREATE (:A {x: i, y: i / 127, t: 't' + toString(i)})`, as-1))
	runWrite(t, on, fmt.Sprintf(`UNWIND range(0, %d) AS i CREATE (:B {z: i})`, bs-1))
	for _, q := range more {
		runWrite(t, on, q)
	}
	return on, off, sample4153(t, on, maxPages)
}

// sample4153 refreshes the statistics of e from at most maxPages pages.
func sample4153(t *testing.T, e *Engine, maxPages int) pagedStatsReport {
	t.Helper()
	pg := pagedGraphOf(e.g)
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	src := &pagedStatsSource{Kernel: pg.Kernel(), NodeIDs: pg.Components().NodeIDs, Store: e.pagedStats, MaxPages: maxPages}
	rep, err := refreshStatisticsPaged(context.Background(), src, mvcc.Snapshot{StartTS: snap.StartTS()}, e.statsCollectorOrInit())
	if err != nil {
		t.Fatal(err)
	}
	e.statsSamples.Store(&rep.samples)
	if !rep.Scaled {
		t.Fatalf("the refresh read all %d pages: no sample", rep.TotalPages)
	}
	return rep
}

// TestJoinReorderStats_TheBoundDecides has two values with about one estimate, far below the 300 rows of :B. The
// sample saw the values of x each alone, so few nodes can have one of them and the filter drives. It saw the
// values of y in groups, so one that it missed may have many more than the estimate, and the written order stays.
func TestJoinReorderStats_TheBoundDecides(t *testing.T) {
	testfw.Begin(t)
	on, off, rep := sampledEngine4153(t, 10_000, 300, 40)
	src := liveResolver(t, on)
	pop := resolveLabelPopulation(src, "A")
	unseen := func(prop string, values int) int64 {
		st, ok := lookupStats(src, "A", prop)
		if !ok {
			t.Fatalf("no statistics of %s", prop)
		}
		for v := range int64(values) {
			if _, hit := st.MCV.Lookup(expr.EquivalentHash(expr.IntegerValue(v)), expr.IntegerValue(v), statsEquivalent); !hit {
				return v
			}
		}
		t.Fatalf("every value of %s is in the list of the most common", prop)
		return 0
	}
	for _, tc := range []struct {
		prop   string
		value  int64
		drives bool
	}{
		{"x", unseen("x", 10_000), true},
		{"y", unseen("y", 78), false},
	} {
		v := expr.IntegerValue(tc.value)
		est := statsEqualityEstimate(src, "A", tc.prop, v)
		r, ok := statsSampledEquality(src, "A", tc.prop, v, pop)
		if !ok || est.rows >= 300 || (r.high < 300) != tc.drives {
			t.Fatalf("%s = %d: estimate %g, interval %+v (%v): the fixture does not tell the two apart", tc.prop, tc.value, est.rows, r, ok)
		}
		cost, ok, err := (&reorderCosts{labelSrc: src, totalNodes: 10_300}).of(context.Background(),
			ir.NewSelectionExpr("", eqPredOn("a", tc.prop, tc.value), &ir.NodeByLabelScan{NodeVar: "a", Label: "A"}))
		if !ok || err != nil || cost.rows.source != estStats || cost.rowsHi() < r.high-1e-6 || cost.far().rowsHi() < r.highest-1e-6 || cost.farErr <= cost.rowsErr && tc.drives {
			t.Errorf("%s = %d: the cost %+v (%v, %v) does not hold the interval %+v", tc.prop, tc.value, cost, ok, err, r)
		}
		q := fmt.Sprintf(`MATCH (b:B), (a:A {%s: %d}) RETURN count(*) AS n, sum(a.x) AS s, sum(b.z) AS z`, tc.prop, tc.value)
		before := joinReorderBuildCount.Load()
		got := sortedRows(t, on, q)
		if drives := joinReorderBuildCount.Load() > before; drives != tc.drives {
			t.Errorf("%s = %d (estimate %.0f, at most %.0f of %d pages in %d): the filter drives %v, want %v",
				tc.prop, tc.value, est.rows, r.high, rep.PagesRead, rep.TotalPages, drives, tc.drives)
		}
		if want := sortedRows(t, off, q); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: %v, want %v", q, got, want)
		}
	}
}

// TestStatsSampledEquality_Covers holds the interval against the store for every value of three properties, and names the
// literals of which a sample says nothing.
func TestStatsSampledEquality_Covers(t *testing.T) {
	r := testfw.Begin(t).Rand()
	on, _, _ := sampledEngine4153(t, 6_000, 10, 1+r.IntN(40))
	src := liveResolver(t, on)
	pop := resolveLabelPopulation(src, "A")
	missed := 0
	for v := range int64(6_000) {
		got, ok := statsSampledEquality(src, "A", "x", expr.IntegerValue(v), pop)
		if !ok {
			t.Fatalf("no interval for x = %d", v)
		}
		if got.low > 1 || got.high < 1 || got.lowest > got.low || got.highest < got.high {
			missed++
		}
	}
	for v := range int64(6_000 / 127) { // without the last group, which is not full
		if got, ok := statsSampledEquality(src, "A", "y", expr.IntegerValue(v), pop); !ok || got.highest < 127 || got.lowest > 127 {
			missed++
		}
	}
	if missed > 0 {
		t.Errorf("%d intervals do not hold the number of nodes", missed)
	}
	for name, lit := range map[string]expr.Value{
		"NaN":            expr.FloatValue(math.NaN()),
		"a long text":    expr.StringValue(strings.Repeat("x", 2_000)),
		"a list":         expr.ListValue{expr.IntegerValue(1)},
		"an absent prop": nil,
	} {
		prop := "x"
		if lit == nil {
			prop, lit = "nothing", expr.IntegerValue(1)
		}
		if got, ok := statsSampledEquality(src, "A", prop, lit, pop); ok {
			t.Errorf("%s has the interval %+v", name, got)
		}
	}
	// A count that moved is added to both ends, and too much of it ends the interval.
	was, _ := statsSampledEquality(src, "A", "x", expr.IntegerValue(1), pop)
	moved, stale := pop, pop
	moved.n, stale.n = pop.n+100, pop.n*2
	if now, ok := statsSampledEquality(src, "A", "x", expr.IntegerValue(1), moved); !ok || now.high != was.high+100 {
		t.Errorf("with 100 more nodes at most %g rows (%v), want %g", now.high, ok, was.high+100)
	}
	if got, ok := statsSampledEquality(src, "A", "x", expr.IntegerValue(1), stale); ok {
		t.Errorf("a stale sample gives %+v", got)
	}
	// Another refresh, of all pages, has exact counts and no interval.
	refreshStats(t, on)
	if got, ok := statsSampledEquality(src, "A", "x", expr.IntegerValue(1), pop); ok {
		t.Errorf("exact statistics give the interval %+v", got)
	}
}

// TestReorderSwapWins_ScansTakeTheBoundWithoutAssumption has a filtered outer arm that emits few rows: a count that the
// assumption hides would read a label of a million nodes for each row.
func TestReorderSwapWins_ScansTakeTheBoundWithoutAssumption(t *testing.T) {
	testfw.Begin(t)
	exact := func(n float64) estimate { return estimate{rows: n, source: estExact} }
	outer := componentCost{drain: exact(1e6), rows: exact(100)}
	inner := componentCost{drain: exact(1e6), rows: estimate{rows: 5, source: estStats}, rowsErr: 5}
	if !reorderSwapWins(outer, inner) {
		t.Fatal("ten rows at most do not drive in place of 100")
	}
	inner.farErr = 7_000
	if reorderSwapWins(outer, inner) {
		t.Error("an arm that may have 7,000 rows drives in place of one that has 100")
	}
	bare := componentCost{drain: exact(1_000), rows: exact(1_000)}
	if !reorderSwapWins(bare, inner) {
		t.Error("the case of rmp #4153 is declined")
	}
}
