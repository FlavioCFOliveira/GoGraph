package csr_test

import (
	"cmp"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// TestCSR_CrossProcess_ByteEqual verifies that two CSR instances built
// from identical inputs produce byte-equal vertex and edge slices.
//
// This is a same-process proxy for the cross-process stability guarantee:
// BuildFromAdjList must be a pure function of its input — same
// AdjList state produces the same vertices[] and edges[] arrays.
// Because the Mapper uses a deterministic FNV-1a hash (not a
// process-local maphash seed), the NodeID assignment is stable across
// processes, so byte-equality here implies byte-equality cross-process
// for the same (shape, seed) pair.
//
// The fixture is BarabasiAlbert(n=1000, m0=3, seed=42): large enough
// to stress the offset computation, small enough for a short-layer test.
func TestCSR_CrossProcess_ByteEqual(t *testing.T) {
	t.Parallel()

	shape := shapegen.BarabasiAlbert(1000, 3, 42)

	buildCSR := func() *csr.CSR[int64] {
		g, err := shape.Build(adjlist.Config{})
		lpgtest.Own(t, g)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		return csr.BuildFromAdjList(sortedAdjList(t, g))
	}

	c1 := buildCSR()
	c2 := buildCSR()

	v1, v2 := c1.VerticesSlice(), c2.VerticesSlice()
	if len(v1) != len(v2) {
		t.Fatalf("vertices length mismatch: %d vs %d", len(v1), len(v2))
	}
	for i := range v1 {
		if v1[i] != v2[i] {
			t.Errorf("vertices[%d] mismatch: %d vs %d", i, v1[i], v2[i])
			break
		}
	}

	e1, e2 := c1.EdgesSlice(), c2.EdgesSlice()
	if len(e1) != len(e2) {
		t.Fatalf("edges length mismatch: %d vs %d", len(e1), len(e2))
	}
	for i := range e1 {
		if e1[i] != e2[i] {
			t.Errorf("edges[%d] mismatch: %d vs %d", i, e1[i], e2[i])
			break
		}
	}

	// BarabasiAlbert carries no weight payload (int64 sentinel 0 for all
	// edges), but WeightsSlice is populated because W=int64 is not struct{}.
	// Verify the weight arrays are also byte-equal.
	w1, w2 := c1.WeightsSlice(), c2.WeightsSlice()
	if (w1 == nil) != (w2 == nil) {
		t.Fatalf("weights nil-ness mismatch: c1=%v c2=%v", w1 == nil, w2 == nil)
	}
	if len(w1) != len(w2) {
		t.Fatalf("weights length mismatch: %d vs %d", len(w1), len(w2))
	}
	for i := range w1 {
		if w1[i] != w2[i] {
			t.Errorf("weights[%d] mismatch: %d vs %d", i, w1[i], w2[i])
			break
		}
	}

	t.Logf("CSR byte-equal: vertices=%d edges=%d weights=%d", len(v1), len(e1), len(w1))
}

// sortedAdjList copies g into an adjacency list in KEY order (nodes by
// ascending key, each node's relationships by ascending (neighbour key,
// weight)), exactly as the in-package shapeAdjList of the subprocess
// handler does. The paged engine allocates node and relationship ids per
// transaction stream, so two builds of one shape agree on keys, not ids.
func sortedAdjList(t *testing.T, g *lpg.Graph[int, int64]) *adjlist.AdjList[int, int64] {
	t.Helper()
	p := lpgtest.Project(t, g)
	type arc struct{ dst, w int64 }
	var keys []int
	p.Walk(func(_ graph.NodeID, k int) bool { keys = append(keys, k); return true })
	slices.Sort(keys)
	a := adjlist.New[int, int64](adjlist.Config{})
	for _, k := range keys {
		if err := a.AddNode(k); err != nil {
			t.Fatalf("AddNode %d: %v", k, err)
		}
	}
	for _, k := range keys {
		var arcs []arc
		for d, w := range p.Neighbours(k) {
			arcs = append(arcs, arc{int64(d), w})
		}
		slices.SortFunc(arcs, func(x, y arc) int { return cmp.Or(cmp.Compare(x.dst, y.dst), cmp.Compare(x.w, y.w)) })
		for _, e := range arcs {
			if err := a.AddEdge(k, int(e.dst), e.w); err != nil {
				t.Fatalf("AddEdge %d->%d: %v", k, e.dst, err)
			}
		}
	}
	return a
}
