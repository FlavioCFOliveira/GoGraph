//go:build soak || nightly

package mst_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// track logs the wall time and the peak heap of a dataset run when it ends.
// HeapSys never shrinks, so it estimates the largest heap of the process so far.
func track(t *testing.T, name string) {
	t.Helper()
	start := time.Now()
	t.Cleanup(func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		t.Logf("dataset=%s wall=%.1fs peakheap=%dMiB", name, time.Since(start).Seconds(), m.HeapSys>>20)
	})
}

// TestDatasetSpanningTree verifies the cycle optimality of Prim's tree and
// Kruskal's forest on a subsample of the synthetic road graph.
func TestDatasetSpanningTree(t *testing.T) {
	env := testfw.Begin(t)
	const name = "dimacs9-24k"
	datasets.Require(t, env, name)
	track(t, name)
	a, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if a, err = datasets.Subsample(env, a, 10_000); err != nil {
		t.Fatal(err)
	}
	g := &oracle.Graph[float64]{N: a.N}
	for i := range a.Src {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: a.Src[i], To: a.Dst[i], W: a.W[i]})
	}
	c := g.CSR(t).BuildSymmetric()
	edges, total, err := search.KruskalMSTCtx(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	tree := make([]oracle.Arc[float64], 0, len(edges))
	for _, e := range edges {
		tree = append(tree, oracle.Arc[float64]{From: e.From, To: e.To, W: e.Weight})
	}
	if err := oracle.CheckForest(g, tree, total); err != nil {
		t.Errorf("Kruskal: %v", err)
	}
	root := graph.NodeID(env.Rand().IntN(a.N))
	parent, found, weight, err := search.PrimMSTCtx(t.Context(), c, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := oracle.CheckTree(g, root, parent, found, weight); err != nil {
		t.Errorf("Prim: %v", err)
	}
	t.Logf("%d nodes, %d edges, forest of %d edges and weight %v, tree of weight %v", a.N, len(g.Arcs), len(edges), total, weight)
}
