package csr

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// radix_test.go — rmp #3050.
//
// Differential proof that the radix path orders a run EXACTLY as the merge sort
// it replaces: every column, byte for byte, including the relative order of the
// handle-0 residual that the total key cannot separate. The weights column
// carries each slot's input position, so any difference in the permutation —
// not only in the sorted keys — is visible.

func TestRadixSortRun_IdenticalToMergeSort(t *testing.T) {
	t.Parallel()
	type shape struct {
		name     string
		n        int
		destSpan uint64 // destinations drawn from [base, base+destSpan)
		base     uint64
		handles  bool
		weights  bool
	}
	shapes := []shape{
		{"just_above_cutoff", radixSortCutoff + 1, 64, 0, true, true},
		{"dense_parallel", 2000, 16, 0, true, true},
		{"sparse_wide", 3000, 1 << 30, 0, true, true},
		{"high_bytes_only", 1500, 1 << 8, 1 << 24, true, true},
		{"no_handles", 2500, 300, 0, false, true},
		{"no_weights", 2500, 300, 0, true, false},
		{"no_columns", 2500, 300, 0, false, false},
		{"constant_destination", 1000, 1, 7, true, true},
	}
	for si, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			// One generator per subtest: a shared *rand.Rand is not safe for
			// the parallel subtests, and a per-shape seed keeps each one
			// reproducible.
			rng := rand.New(rand.NewPCG(3050, uint64(si))) //nolint:gosec // G404: fixed seed for a reproducible differential input.
			for trial := 0; trial < 4; trial++ {
				edges := make([]graph.NodeID, s.n)
				var weights []int
				var handles []uint64
				if s.weights {
					weights = make([]int, s.n)
				}
				if s.handles {
					handles = make([]uint64, s.n)
				}
				for i := range edges {
					edges[i] = graph.NodeID(s.base + rng.Uint64N(s.destSpan))
					if weights != nil {
						weights[i] = i
					}
					if handles != nil && rng.IntN(3) != 0 { // a third stay handle 0
						handles[i] = rng.Uint64N(8) // duplicates on purpose
					}
				}
				wantE, wantW, wantH := slices.Clone(edges), slices.Clone(weights), slices.Clone(handles)
				n := s.n
				mergeSortRun(wantE, wantW, wantH, make([]graph.NodeID, n), make([]int, n), make([]uint64, n))

				gotE, gotW, gotH := slices.Clone(edges), slices.Clone(weights), slices.Clone(handles)
				ok := radixSortRun(gotE, gotW, gotH, make([]uint64, n), make([]uint64, n),
					make([]graph.NodeID, n), make([]int, n), make([]uint64, n))
				if !ok {
					t.Fatalf("radixSortRun declined a representable run")
				}
				if !slices.Equal(gotE, wantE) || !slices.Equal(gotW, wantW) || !slices.Equal(gotH, wantH) {
					t.Fatalf("trial %d: radix output differs from merge sort output", trial)
				}
			}
		})
	}
}

// TestRadixSortRun_DeclinesWideDestination pins the fallback: a destination the
// packed key cannot hold leaves the run untouched and reports false, and
// OrderRuns still orders such a run through the merge sort.
func TestRadixSortRun_DeclinesWideDestination(t *testing.T) {
	t.Parallel()
	n := radixSortCutoff + 10
	edges := make([]graph.NodeID, n)
	for i := range edges {
		edges[i] = graph.NodeID(n - i)
	}
	edges[n/2] = graph.NodeID(math.MaxUint32) + 1
	orig := slices.Clone(edges)
	if radixSortRun[int](edges, nil, nil, make([]uint64, n), make([]uint64, n), make([]graph.NodeID, n), nil, nil) {
		t.Fatal("radixSortRun accepted a destination above MaxUint32")
	}
	if !slices.Equal(edges, orig) {
		t.Fatal("a declined run was modified")
	}
	OrderRuns[int]([]uint64{0, uint64(n)}, edges, nil, nil)
	if !slices.IsSorted(edges) {
		t.Fatal("OrderRuns did not order a run carrying a wide destination")
	}
}

// TestOrderRuns_RadixPathMatchesMergeAcrossSources runs the whole OrderRuns
// entry point on a CSR mixing short, mid-length and radix-length runs, against
// the same arrays ordered run by run with the merge sort alone.
func TestOrderRuns_RadixPathMatchesMergeAcrossSources(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(3050, 2)) //nolint:gosec // G404: fixed seed for a reproducible differential input.
	lens := []int{0, 1, 5, 32, 33, 200, 256, 257, 1200, 4000, 3}
	verts := make([]uint64, 1, len(lens)+1)
	for _, l := range lens {
		verts = append(verts, verts[len(verts)-1]+uint64(l))
	}
	m := int(verts[len(verts)-1])
	edges := make([]graph.NodeID, m)
	weights := make([]float64, m)
	handles := make([]uint64, m)
	for i := range edges {
		edges[i] = graph.NodeID(rng.Uint64N(500))
		weights[i] = float64(i)
		if rng.IntN(2) == 0 {
			handles[i] = rng.Uint64N(4)
		}
	}
	wantE, wantW, wantH := slices.Clone(edges), slices.Clone(weights), slices.Clone(handles)
	for i := 0; i+1 < len(verts); i++ {
		lo, hi := verts[i], verts[i+1]
		k := int(hi - lo)
		mergeSortRun(wantE[lo:hi], wantW[lo:hi], wantH[lo:hi],
			make([]graph.NodeID, k), make([]float64, k), make([]uint64, k))
	}
	OrderRuns(verts, edges, weights, handles)
	if !slices.Equal(edges, wantE) || !slices.Equal(weights, wantW) || !slices.Equal(handles, wantH) {
		t.Fatal("OrderRuns output differs from the per-run merge sort output")
	}
}
