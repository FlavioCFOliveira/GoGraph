package csr_test

// build_live_test.go — regression gate for #1790 (sprint 250): a dead node
// (tombstoned, its arcs still in the adjacency) used to leave ghost edges in a
// CSR built for search, because BuildFromAdjList reads the raw adjacency.
// BuildFromAdjListLive(adj, live) must omit every arc incident to a node live
// reports dead, so the snapshot reflects exactly the live topology.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// arcs reconstructs every (src,dst) arc in c from its offsets + edges arrays.
func arcs(c *csr.CSR[float64]) [][2]graph.NodeID {
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	var out [][2]graph.NodeID
	for src := 0; src+1 < len(verts); src++ {
		for p := verts[src]; p < verts[src+1]; p++ {
			out = append(out, [2]graph.NodeID{graph.NodeID(src), edges[p]})
		}
	}
	return out
}

// liveFixture returns a three-node adjacency list a->b->c and a liveness
// filter under which b is dead: the shape a tombstone-only removal used to
// leave behind (#1790), stated directly on the adjacency list now that the
// in-memory engine that produced it is gone (task 3532).
func liveFixture(t *testing.T) (*adjlist.AdjList[string, float64], graph.NodeID, func(graph.NodeID) bool) {
	t.Helper()
	a := adjlist.New[string, float64](adjlist.Config{})
	for _, k := range []string{"a", "b", "c"} {
		if err := a.AddNode(k); err != nil {
			t.Fatalf("AddNode %s: %v", k, err)
		}
	}
	if err := a.AddEdge("a", "b", 5); err != nil {
		t.Fatalf("AddEdge a->b: %v", err)
	}
	if err := a.AddEdge("b", "c", 5); err != nil {
		t.Fatalf("AddEdge b->c: %v", err)
	}
	bID, ok := a.Mapper().Lookup("b")
	if !ok {
		t.Fatal("b is not interned")
	}
	return a, bID, func(id graph.NodeID) bool { return id != bID }
}

func TestBuildLive_NoGhostEdgesAfterTombstone_1790(t *testing.T) {
	adj, bID, liveFn := liveFixture(t)

	// Raw build is liveness-agnostic: it still carries b's two arcs.
	raw := csr.BuildFromAdjList(adj)
	if raw.Size() != 2 {
		t.Fatalf("raw build size = %d, want 2 (documents the liveness-agnostic contract)", raw.Size())
	}

	// Live build must omit every arc incident to the dead node.
	live := csr.BuildFromAdjListLive(adj, liveFn)
	for _, a := range arcs(live) {
		if a[0] == bID || a[1] == bID {
			t.Errorf("live CSR contains ghost arc %v incident to dead node b (id=%d)", a, bID)
		}
	}
	if live.Size() != 0 {
		t.Errorf("live CSR size = %d, want 0 (both edges were incident to b)", live.Size())
	}
}

func TestBuildLive_NilFilterMatchesRaw_1790(t *testing.T) {
	// With no liveness filter the live build is identical to the raw build.
	adj := adjlist.New[string, float64](adjlist.Config{})
	for _, k := range []string{"x", "y", "z"} {
		_ = adj.AddNode(k)
	}
	_ = adj.AddEdge("x", "y", 1)
	_ = adj.AddEdge("y", "z", 2)
	_ = adj.AddEdge("x", "z", 3)

	raw := csr.BuildFromAdjList(adj)
	live := csr.BuildFromAdjListLive(adj, nil)
	if raw.Size() != live.Size() || raw.Size() != 3 {
		t.Fatalf("size mismatch: raw=%d live=%d want 3", raw.Size(), live.Size())
	}
	rawArcs, liveArcs := arcs(raw), arcs(live)
	if len(rawArcs) != len(liveArcs) {
		t.Fatalf("arc count mismatch raw=%d live=%d", len(rawArcs), len(liveArcs))
	}
	for i := range rawArcs {
		if rawArcs[i] != liveArcs[i] {
			t.Errorf("arc %d differs: raw=%v live=%v", i, rawArcs[i], liveArcs[i])
		}
	}
}
