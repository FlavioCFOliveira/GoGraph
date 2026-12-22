package centrality

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestScaledDependencies runs scaledDependencies, which production reaches only
// when a path count exceeds float64, on small random multigraphs, where the
// ordinary accumulation of the same sweep is the reference (rmp #3799).
func TestScaledDependencies(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	positive := 0
	for range testfw.AtLeast(r, 60) {
		n := testfw.IntBetween(r, 2, 40)
		verts, edges, weights := randomArcs(r, n, testfw.IntBetween(r, 1, 5*n))
		pred := newPredArena(n, computeInDegrees(n, verts, edges))
		sigma, delta := make([]float64, n), make([]float64, n)
		hops, dist := make([]int, n), make([]float64, n)
		var queue, stack []int
		h := newWeightedHeap(n)
		for s := range n {
			compare := func(kernel string, want, got []float64) {
				t.Helper()
				for v := range want {
					if math.Abs(want[v]-got[v]) > 1e-12*math.Max(1, want[v]) {
						t.Fatalf("%s, source %d: id %d gains %v, want %v\nverts %v\nedges %v\nweights %v", kernel, s, v, got[v], want[v], verts, edges, weights)
					}
					if want[v] > 0 {
						positive++
					}
				}
			}
			// The sweep leaves the stack, the predecessors and the counts in
			// place; the scaled form derives its own counts.
			want, got := make([]float64, n), make([]float64, n)
			queue, stack = brandesSource(s, n, verts, edges, sigma, hops, delta, pred, want, queue, stack)
			clear(delta)
			scaledDependencies(s, stack, pred, sigma, hops, delta, got)
			compare("unweighted", want, got)

			want, got = make([]float64, n), make([]float64, n)
			weightedBrandesSource(s, n, verts, edges, weights, sigma, dist, delta, pred, want, &stack, h, false)
			clear(delta)
			scaledDependencies(s, stack, pred, sigma, dist, delta, got)
			compare("weighted", want, got)

			// On weights without rounding the two searches are the same.
			got = make([]float64, n)
			weightedBrandesSource(s, n, verts, edges, weights, sigma, dist, delta, pred, got, &stack, h, true)
			if i, same := bitsEqual(want, got); !same {
				t.Fatalf("source %d: id %d gains %v with weightedSearchRounded, %v without\nverts %v\nedges %v\nweights %v", s, i, got[i], want[i], verts, edges, weights)
			}
		}
	}
	if positive < 1000 {
		t.Errorf("only %d positive dependencies compared", positive)
	}
}

// randomArcs draws the arrays of a CSR of n ids and m arcs, parallel arcs and
// self-loops included, with small integer weights so that paths tie.
func randomArcs(r *rand.Rand, n, m int) (verts []uint64, edges []graph.NodeID, weights []float64) {
	verts = make([]uint64, n+1)
	for range m {
		verts[1+r.IntN(n)]++
	}
	for i := range n {
		verts[i+1] += verts[i]
	}
	for range m {
		edges = append(edges, graph.NodeID(r.IntN(n)))
		weights = append(weights, float64(1+r.IntN(3)))
	}
	return verts, edges, weights
}

// TestValidateBrandesWeightsRounds checks which weights send a graph to
// weightedSearchRounded (rmp #3815, #3816).
func TestValidateBrandesWeightsRounds(t *testing.T) {
	testfw.Begin(t)
	const n = 1000
	for _, tc := range []struct {
		name    string
		weights []float64
		want    bool
	}{
		{"no arc", nil, false},
		{"equal", []float64{0.1, 0.1}, false},
		{"smallest float", []float64{math.SmallestNonzeroFloat64}, true}, // its half underflows
		{"equal, large", []float64{1e300, 1e300}, false},
		{"far apart, sums exact enough", []float64{1, 1e-12}, false},
		{"lost in the longest path", []float64{1, 1e-20}, true},
		{"longest path overflows", []float64{1e308, 1e308}, true},
	} {
		if got, err := validateBrandesWeights(tc.weights, n, len(tc.weights)); err != nil || got != tc.want {
			t.Errorf("%s: %t, %v; want %t", tc.name, got, err, tc.want)
		}
	}
}
