package community

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestWeightedLeiden_StrongPairs(t *testing.T) {
	testfw.Begin(t).Parallel()
	// Keep the topology fixed and swap the heavy and light sides.
	for _, tc := range []struct {
		weights [8]float64
		pair    int
	}{
		{[8]float64{100, 1, 100, 1, 1, 100, 100, 1}, 1},
		{[8]float64{1, 100, 1, 100, 100, 1, 1, 100}, 3},
	} {
		p, err := WeightedLeiden(fourCycle(tc.weights), LeidenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if p.NumCommunities != 2 || p.Community[0] != p.Community[tc.pair] ||
			p.Community[2] != p.Community[4-tc.pair] {
			t.Fatalf("weights %v: expected 0 paired with %d, got %v", tc.weights, tc.pair, p)
		}
	}
}

// The two pairs have internal weights 4 and 2 and total degrees 10 and 6.
// Contracting them must preserve Q = 6/8 - (10/16)^2 - (6/16)^2.
func TestWeightedLeiden_Modularity(t *testing.T) {
	testfw.Begin(t).Parallel()
	c := fourCycle([8]float64{4, 1, 4, 1, 1, 2, 2, 1})
	weights, err := leidenWeights(c)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := aggGraphFromCSR(c, c.LiveMask(), weights)
	comm := []int{0, 0, 1, 1}
	const want = 0.21875
	if q := g.modularity(comm, 1); q != want {
		t.Fatalf("Q = %g, want %g", q, want)
	}
	next, projected := g.aggregate(comm, comm, nil)
	if q := next.modularity(projected, 1); q != want {
		t.Fatalf("contracted Q = %g, want %g", q, want)
	}
}

func TestWeightedLeiden_UniformWeights(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, w := range []float64{1, math.SmallestNonzeroFloat64, math.MaxFloat64} {
		// Slot 1 has no incident arcs. Both directions of 0-2 are repeated.
		c := csr.FromArrays([]uint64{0, 2, 2, 5, 6}, []graph.NodeID{2, 2, 0, 0, 3, 2},
			[]float64{w, w, w, w, w, w}, 3, 6)
		for _, resolution := range []float64{1, 10} {
			opts := LeidenOptions{Resolution: resolution}
			got, err := WeightedLeiden(c, opts)
			want := Leiden(c, opts)
			if err != nil || !samePartition(got, want) || got.Community[1] != -1 {
				t.Fatalf("weight %g resolution %g: got %v, %v, want %v", w, resolution, got, err, want)
			}
		}
	}
}

func TestWeightedLeiden_InvalidWeights(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, ws := range [][]float64{nil, {1}, {1, 0}, {1, -1}, {1, math.NaN()},
		{1, math.Inf(1)}, {1, math.Inf(-1)}, {math.MaxFloat64, math.SmallestNonzeroFloat64}} {
		c := csr.FromArrays([]uint64{0, 1, 2}, []graph.NodeID{1, 0}, ws, 2, 2)
		p, err := WeightedLeiden(c, LeidenOptions{})
		if !errors.Is(err, ErrInvalidWeight) || p.Community != nil || p.NumCommunities != 0 {
			t.Fatalf("weights %v: got %v, %v", ws, p, err)
		}
	}
}

func TestWeightedLeiden_EmptyAndCancelled(t *testing.T) {
	testfw.Begin(t).Parallel()
	c := csr.FromArrays[float64]([]uint64{0, 0, 0}, nil, nil, 2, 0)
	p, err := WeightedLeiden(c, LeidenOptions{})
	if err != nil || p.NumCommunities != 0 || !slices.Equal(p.Community, []int{-1, -1}) {
		t.Fatalf("edgeless: got %v, %v", p, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p, err = WeightedLeidenCtx(ctx, c, LeidenOptions{})
	if !errors.Is(err, context.Canceled) || p.Community != nil || p.NumCommunities != 0 {
		t.Fatalf("cancelled: got %v, %v", p, err)
	}
}

func TestWeightedLeiden_SharedCSR(t *testing.T) {
	testfw.Begin(t).Parallel()
	ws := [8]float64{0.25, 8, 0.25, 8, 8, 0.25, 0.25, 8}
	c := fourCycle(ws)
	want := Partition{Community: []int{0, 1, 1, 0}, NumCommunities: 2}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				p, err := WeightedLeidenCtx(t.Context(), c, LeidenOptions{})
				if err != nil || !samePartition(p, want) {
					t.Errorf("got %v, %v, want %v", p, err, want)
					return
				}
				_ = Leiden(c, LeidenOptions{})
			}
		})
	}
	wg.Wait()
	if !slices.Equal(ws[:], c.WeightsSlice()) {
		t.Fatal("input weights changed")
	}
}
