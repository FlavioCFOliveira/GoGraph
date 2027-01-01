package expandinto_test

// exponent_test.go — the growth of the closing hop in the out-degree (#2152), and the contract of
// the fitter.
//
// Layer: short. The cost is the number of relationships and nodes that PROFILE counts, which is the
// same in every run. It was wall time before, in the soak layer, and failed when other work ran on
// the machine (rmp #4151). Time belongs to the benchmarks of this package.

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/expandinto"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestFitExponent_RejectsBadInput pins the fit's own contract: it must return NaN
// rather than a plausible number when it cannot compute an exponent. A harness that
// silently returns a wrong figure with full confidence is the failure mode this whole
// package's comments warn about.
func TestFitExponent_RejectsBadInput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		degrees []int
		costs   []float64
	}{
		{"length mismatch", []int{1, 2}, []float64{1}},
		{"single point", []int{1}, []float64{1}},
		{"empty", nil, nil},
		{"zero degree", []int{0, 2}, []float64{1, 2}},
		{"zero cost", []int{1, 2}, []float64{0, 2}},
		{"negative cost", []int{1, 2}, []float64{-1, 2}},
		{"repeated degree (no spread)", []int{4, 4}, []float64{1, 2}},
		// Distinct as ints, one value as float64 (2^53+1 rounds to 2^53): the
		// x = log(degree) values have no spread, so the slope is undefined. The
		// old integer distinctness check let it through and returned a finite
		// slope (rmp #2618).
		{"degrees equal as float64", []int{1 << 53, 1<<53 + 1}, []float64{1, 2}},
	} {
		if got := expandinto.FitExponent(tc.degrees, tc.costs); !math.IsNaN(got) {
			t.Fatalf("%s: FitExponent = %v, want NaN", tc.name, got)
		}
	}
	// A clean power law must be recovered exactly: cost = d^2.
	exp := expandinto.FitExponent([]int{2, 4, 8, 16}, []float64{4, 16, 64, 256})
	if math.Abs(exp-2) > 1e-9 {
		t.Fatalf("FitExponent on an exact d^2 series = %v, want 2", exp)
	}
}

// exponentNodes is small because every count is a multiple of it, so the slope in log space does not
// depend on it. It is more than twice the largest degree, so that the ring closes no cycle of its own.
const exponentNodes = 100

// storageReads returns the reads that PROFILE counts in the plan n.
func storageReads(n *exec.PlanNode) (reads int64) {
	if n.DbHitsKnown {
		reads = n.DbHits
	}
	for i := range n.Children {
		reads += storageReads(&n.Children[i])
	}
	return reads
}

// seedSweep returns one ring for each of degrees.
func seedSweep(t *testing.T, degrees []int) []*lpg.Graph[string, float64] {
	t.Helper()
	gs := make([]*lpg.Graph[string, float64], len(degrees))
	for i, d := range degrees {
		g, err := expandinto.SeedRing(exponentNodes, d, true)
		if err != nil {
			t.Fatalf("SeedRing(%d, %d): %v", exponentNodes, d, err)
		}
		fixture.CloseAtCleanup(t, g)
		gs[i] = g
	}
	return gs
}

// sweepExponent fits the growth of the storage reads of q over degrees, each with its graph in gs,
// with the seek on or off.
func sweepExponent(t *testing.T, q string, degrees []int, gs []*lpg.Graph[string, float64], seek bool) float64 {
	t.Helper()
	costs := make([]float64, 0, len(degrees))
	for _, g := range gs {
		eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{DisableExpandIntoSeek: !seek})
		res, err := eng.Run(t.Context(), "PROFILE "+q, nil)
		if err != nil {
			t.Fatalf("Run(%q): %v", q, err)
		}
		for res.Next() { // drains
		}
		if err := res.Err(); err != nil {
			t.Fatalf("Err(%q): %v", q, err)
		}
		costs = append(costs, float64(storageReads(res.Profile())))
		_ = res.Close()
	}
	exp := expandinto.FitExponent(degrees, costs)
	t.Logf("seek=%t degrees=%v reads=%v exponent=%.3f", seek, degrees, costs, exp)
	if math.IsNaN(exp) {
		t.Fatal("the fit gives NaN")
	}
	return exp
}

// TestClosingHopExponentFalls: the seek of a bound destination changes the KIND of growth of the
// 2-cycle. The open hop gives n·d rows. The filter reads all d relationships of the bound end for each
// of them, so its exponent goes to 2; the seek reads only those that match, and the open hop alone
// is left, with an exponent of at most 1.
func TestClosingHopExponentFalls(t *testing.T) {
	t.Parallel()
	degrees := []int{8, 16, 32}
	gs := seedSweep(t, degrees)
	filter := sweepExponent(t, expandinto.ClosingQuery, degrees, gs, false)
	seek := sweepExponent(t, expandinto.ClosingQuery, degrees, gs, true)
	if seek > 1 || filter < 1.7 {
		t.Fatalf("the closing hop grows with an exponent of %.3f with the seek, want at most 1, and of %.3f "+
			"with the filter, want nearly 2: the seek does not engage, or the hop enumerates again", seek, filter)
	}
}

// TestTriangleExponentStaysAboveTheClosingHop pins the limit of the seek. The middle hop of a
// triangle is open, so it gives n·d² rows however the closing hop runs, as in Neo4j.
func TestTriangleExponentStaysAboveTheClosingHop(t *testing.T) {
	t.Parallel()
	degrees := []int{4, 8, 16}
	gs := seedSweep(t, degrees)
	triangle := sweepExponent(t, expandinto.TriangleQuery, degrees, gs, true)
	cycle := sweepExponent(t, expandinto.ClosingQuery, degrees, gs, true)
	if triangle < cycle+0.5 {
		t.Fatalf("the triangle grows with an exponent of %.3f, the 2-cycle with %.3f: the open middle hop "+
			"of the triangle is no longer read, or this test does not measure it", triangle, cycle)
	}
}
