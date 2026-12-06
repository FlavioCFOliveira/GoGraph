package csrorder

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// unordered_scatter_test.go — the guard that the "unordered" arm really is
// unordered (rmp #3172).

// Per-run bounds on two order statistics of a hub's destination run.
//
// The inversion fraction is the share of destination pairs that are out of
// order: 0 for an ascending run, 1 for a descending one, mean 0.5 and standard
// deviation about 0.043 for a uniformly random permutation of 64. The descent
// fraction is the share of ADJACENT pairs that step down: 0 for an ascending run,
// 1/63 for an ascending run rotated at one point, 1 for a descending run and
// 62/63 for a rotated descending one. A rotated run has an inversion fraction
// near 0.5 and is therefore caught only by the descent bounds.
//
// Measured on the degree-64 short-layer fixture across its 128 hubs: inversion
// fraction 0.429 to 0.591, descent fraction 0.540 to 0.730. The upper descent
// bound leaves room above that measured maximum and still rejects a rotated
// descending run.
const (
	minRunInversionFraction = 0.25
	maxRunInversionFraction = 0.75
	minRunDescentFraction   = 0.25
	maxRunDescentFraction   = 0.90
)

// TestUnorderedArrays_AreActuallyUnordered guards the other direction: if the
// fixture happened to insert destinations in ascending order, the "unordered" arm
// would already be ordered, the ordering pass would take its cheap
// already-ordered path, and BenchmarkOrderRuns would report a cost the real build
// never pays.
//
// This is the assertion that makes [destStride] load-bearing rather than
// decorative.
//
// It bounds the inversion and descent fractions of EVERY hub run. The earlier
// form failed only when no run anywhere held a descent, so an ascending layout
// passed as soon as one hub's destinations wrapped round the target space, and a
// descending layout always passed (rmp #3172). A descending layout is rejected
// too, and so is a rotation of either: each would put the ordering pass on an
// input it handles in a few long runs instead of the scattered one the
// benchmarks claim to measure.
func TestUnorderedArrays_AreActuallyUnordered(t *testing.T) {
	t.Parallel()

	g := smallHubGraph(t, 64)
	vertices, edges, _, _ := UnorderedArrays(g.AdjList())

	var hubs int
	for i := 0; i+1 < len(vertices); i++ {
		run := edges[vertices[i]:vertices[i+1]]
		if len(run) < 2 {
			continue
		}
		hubs++
		inv, desc := runDisorder(run)
		invFrac := float64(inv) / float64(len(run)*(len(run)-1)/2)
		descFrac := float64(desc) / float64(len(run)-1)
		if invFrac < minRunInversionFraction || invFrac > maxRunInversionFraction ||
			descFrac < minRunDescentFraction || descFrac > maxRunDescentFraction {
			t.Fatalf("hub run at vertex %d (degree %d): inversion fraction %.3f (want [%.2f, %.2f]), "+
				"descent fraction %.3f (want [%.2f, %.2f]): the fixture's destination scatter is "+
				"broken, so the ordering benchmarks would measure an ordered, reverse-ordered or "+
				"rotated run instead of a real sort",
				i, len(run), invFrac, minRunInversionFraction, maxRunInversionFraction,
				descFrac, minRunDescentFraction, maxRunDescentFraction)
		}
	}
	if hubs == 0 {
		t.Fatal("the fixture has no run of degree >= 2: nothing was checked")
	}
}

// runDisorder returns the number of inverted pairs in run (i < j with
// run[i] > run[j]) and the number of descents (run[k] > run[k+1]). It is
// quadratic, which is cheap at the guard's degree of 64.
func runDisorder(run []graph.NodeID) (inversions, descents int) {
	for a := range run {
		if a+1 < len(run) && run[a] > run[a+1] {
			descents++
		}
		for b := a + 1; b < len(run); b++ {
			if run[a] > run[b] {
				inversions++
			}
		}
	}
	return inversions, descents
}
