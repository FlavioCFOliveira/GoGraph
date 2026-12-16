package community

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// plantedLPA builds the planted-partition graph of rmp #3269
// (PlantedPartition(4,32,50,2), seed 20261207) as the quality benchmark
// does: the generator's node keys 0..127 become the dense NodeIDs, so the
// blocks are contiguous id ranges, and the CSR is the symmetric projection.
// It returns the CSR and the ground-truth block of every node.
func plantedLPA(t *testing.T) (*csr.CSR[struct{}], []int) {
	t.Helper()
	g, err := shapegen.PlantedPartition(4, 32, 50, 2, 20261207).Build(adjlist.Config{})
	lpgtest.Own(t, g)
	if err != nil {
		t.Fatalf("PlantedPartition Build: %v", err)
	}
	a := lpgtest.Project(t, g)
	n := int(a.Order())
	gt := make([]int, n)
	var arcs [][2]int
	for v := range n {
		pv, ok := g.GetNodeProperty(v, "block_id")
		if !ok {
			t.Fatalf("node %d: no block_id", v)
		}
		b, _ := pv.Int64()
		gt[v] = int(b)
		for u := range a.Neighbours(v) {
			arcs = append(arcs, [2]int{v, u})
		}
	}
	return arcsCSR(t, n, arcs).BuildSymmetric(), gt
}

// TestLabelPropagation_PlantedRegression is the regression test of rmp
// #3269. The former deterministic rule (NodeID visit order, smallest-label
// tie-break, switch on a tie) merged this graph into one community (NMI 0),
// while NetworkX asyn_lpa_communities and igraph reach NMI 0.998 on it. The
// Raghavan-Albert-Kumara rule must recover the four planted blocks with the
// default options, and no seed in a small range may collapse the graph.
func TestLabelPropagation_PlantedRegression(t *testing.T) {
	t.Parallel()
	c, gt := plantedLPA(t)

	p := LabelPropagation(c, DefaultLabelPropagationOptions())
	if got := nmi(p.Community, gt, p.NumCommunities, 4); got < 0.95 {
		t.Fatalf("default options: NMI = %.4f, want >= 0.95 (NumCommunities=%d)", got, p.NumCommunities)
	}

	opts := DefaultLabelPropagationOptions()
	for seed := range uint64(16) {
		opts.Seed = seed
		p := LabelPropagation(c, opts)
		if p.NumCommunities == 1 {
			t.Errorf("seed %d: collapsed into one community", seed)
		}
	}
}

// TestLabelPropagation_SeedDeterminism checks that equal seeds give equal
// partitions, raw labels included.
func TestLabelPropagation_SeedDeterminism(t *testing.T) {
	t.Parallel()
	c, _ := plantedLPA(t)
	ctx := context.Background()
	for _, seed := range []uint64{0, 1, 20261207} {
		opts := DefaultLabelPropagationOptions()
		opts.Seed = seed
		a, err := LabelPropagationLabelsCtx(ctx, c, opts)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		b, err := LabelPropagationLabelsCtx(ctx, c, opts)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if !slices.Equal(a, b) {
			t.Fatalf("seed %d: two runs disagree:\n%v\n%v", seed, a, b)
		}
	}
}

// arcsCSR builds a CSR over dense ids 0..n-1 from arcs, every id live.
func arcsCSR(t *testing.T, n int, arcs [][2]int) *csr.CSR[struct{}] {
	t.Helper()
	verts := make([]uint64, n+1)
	for _, e := range arcs {
		verts[e[0]+1]++
	}
	for i := range n {
		verts[i+1] += verts[i]
	}
	edges := make([]graph.NodeID, len(arcs))
	fill := slices.Clone(verts[:n])
	for _, e := range arcs {
		edges[fill[e[0]]] = graph.NodeID(e[1])
		fill[e[0]]++
	}
	csr.OrderRuns[struct{}](verts, edges, nil, nil)
	c := csr.FromArrays[struct{}](verts, edges, nil, uint64(n), uint64(len(arcs)))
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return c
}

// TestLabelPropagation_SynchronousGraphalytics checks synchronous mode
// against the CDLP reference outputs of the LDBC Graphalytics example
// datasets (cdlp.max-iterations = 2), copied verbatim from
// example-directed and example-undirected (files .v, .e and -CDLP;
// LDBC Graphalytics, Apache License 2.0). Vertex ids are mapped to dense
// ids in ascending order, as Graphalytics' smallest-label rule requires.
func TestLabelPropagation_SynchronousGraphalytics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		ids   []int
		edges [][2]int
		want  map[int]int
	}{
		{
			name: "example-directed",
			ids:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			edges: [][2]int{
				{1, 3}, {1, 5}, {2, 4}, {2, 5}, {2, 10}, {3, 1}, {3, 5}, {3, 8}, {3, 10},
				{5, 3}, {5, 4}, {5, 8}, {6, 3}, {6, 4}, {7, 4}, {8, 1}, {9, 4},
			},
			want: map[int]int{1: 1, 2: 2, 3: 3, 4: 4, 5: 1, 6: 1, 7: 2, 8: 3, 9: 2, 10: 1},
		},
		{
			name: "example-undirected",
			ids:  []int{2, 3, 4, 5, 6, 7, 8, 9, 10},
			edges: [][2]int{
				{2, 3}, {2, 4}, {3, 4}, {3, 5}, {3, 8}, {5, 6},
				{5, 8}, {6, 7}, {6, 8}, {6, 9}, {6, 10}, {7, 9},
			},
			want: map[int]int{2: 2, 3: 3, 4: 2, 5: 2, 6: 6, 7: 5, 8: 2, 9: 5, 10: 5},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dense := make(map[int]int, len(tc.ids))
			for i, id := range tc.ids {
				dense[id] = i
			}
			arcs := make([][2]int, len(tc.edges))
			for i, e := range tc.edges {
				arcs[i] = [2]int{dense[e[0]], dense[e[1]]}
			}
			c := arcsCSR(t, len(tc.ids), arcs).BuildSymmetric()
			opts := LabelPropagationOptions{MaxIterations: 2, Mode: LabelPropagationSynchronous}
			labels, err := LabelPropagationLabelsCtx(context.Background(), c, opts)
			if err != nil {
				t.Fatalf("LabelPropagationLabelsCtx: %v", err)
			}
			for i, id := range tc.ids {
				if got := tc.ids[labels[i]]; got != tc.want[id] {
					t.Errorf("vertex %d: label %d, want %d", id, got, tc.want[id])
				}
			}
		})
	}
}

// TestLabelPropagation_SynchronousExactIterations pins the synchronous
// rule on a single edge 0-1: each iteration reads only the previous labels,
// so the two labels swap every iteration and the result depends on the
// parity of MaxIterations. An in-place update would settle on one label.
func TestLabelPropagation_SynchronousExactIterations(t *testing.T) {
	t.Parallel()
	c := arcsCSR(t, 2, [][2]int{{0, 1}}).BuildSymmetric()
	for iters, want := range map[int][]int{1: {1, 0}, 2: {0, 1}, 3: {1, 0}} {
		opts := LabelPropagationOptions{MaxIterations: iters, Mode: LabelPropagationSynchronous}
		got, err := LabelPropagationLabelsCtx(context.Background(), c, opts)
		if err != nil {
			t.Fatalf("iters %d: %v", iters, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("iters %d: labels %v, want %v", iters, got, want)
		}
	}
}

// TestLabelPropagationLabelsCtx_Cancelled checks that a cancelled context
// returns its error and no labels, in both modes.
func TestLabelPropagationLabelsCtx_Cancelled(t *testing.T) {
	t.Parallel()
	c := arcsCSR(t, 2, [][2]int{{0, 1}}).BuildSymmetric()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, mode := range []LabelPropagationMode{LabelPropagationAsynchronous, LabelPropagationSynchronous} {
		labels, err := LabelPropagationLabelsCtx(ctx, c, LabelPropagationOptions{Mode: mode})
		if !errors.Is(err, context.Canceled) || labels != nil {
			t.Errorf("mode %d: got (%v, %v), want (nil, context.Canceled)", mode, labels, err)
		}
	}
}
