package store_test

// open_compact_test.go — rmp #3358: store.Open right-sizes the recovered
// adjacency before returning it.
//
// Layer: short.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// requireCompactedEntry fails unless the adjacency entry of key holds exactly
// the destinations want, with every column at exact length (cap == len).
func requireCompactedEntry(t *testing.T, o *store.Opened[string, float64], key string, want []string) {
	t.Helper()
	g := o.Graph()
	m := g.AdjList().Mapper()
	id, ok := m.Lookup(key)
	if !ok {
		t.Fatalf("%q is not interned after open", key)
	}
	nb, ws, hs := g.AdjList().LoadEntryH(id)
	got := make([]string, 0, len(nb))
	for _, n := range nb {
		k, ok := m.Resolve(n)
		if !ok {
			t.Fatalf("neighbour id %d of %q does not resolve", n, key)
		}
		got = append(got, k)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("%q neighbours = %v, want %v", key, got, want)
	}
	if cap(nb) != len(nb) || cap(ws) != len(ws) || cap(hs) != len(hs) {
		t.Fatalf("%q adjacency is not compacted after store.Open: neighbours len/cap %d/%d, "+
			"weights %d/%d, handles %d/%d", key, len(nb), cap(nb), len(ws), cap(ws), len(hs), cap(hs))
	}
}

// requireEdgeProp fails unless the edge src->dst carries w as "w".
func requireEdgeProp(t *testing.T, o *store.Opened[string, float64], src, dst string, w int64) {
	t.Helper()
	v, ok := o.Graph().GetEdgeProperty(src, dst, "w")
	if !ok || v != lpg.Int64Value(w) {
		t.Fatalf("edge %s->%s property w = %v (present %v), want %d", src, dst, v, ok, w)
	}
}

// TestOpen_CompactsRecoveredAdjacency pins that store.Open returns a graph whose
// adjacency carries no growth slack, and that the compacted graph serves reads
// and durable writes correctly.
//
// The hub's three edges are committed one per transaction, so WAL replay
// appends them one at a time and leaves the columns at capacity 4 for length 3.
// Without the compaction pass at the end of Open the cap == len check fails.
func TestOpen_CompactsRecoveredAdjacency(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	leaves := []string{"a", "b", "c"}

	o, err := store.Open(dir, openOptions())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	commitNodes(t, o.Store(), append([]string{"hub", "d"}, leaves...)...)
	for i, leaf := range leaves {
		tx := o.Store().Begin()
		if err := tx.AddEdge("hub", leaf, float64(i)); err != nil {
			t.Fatalf("AddEdge(hub, %s): %v", leaf, err)
		}
		if err := tx.SetEdgeProperty("hub", leaf, "w", lpg.Int64Value(int64(i))); err != nil {
			t.Fatalf("SetEdgeProperty(hub, %s): %v", leaf, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit edge %s: %v", leaf, err)
		}
	}
	if err := o.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen: the recovered adjacency is compacted and reads are correct.
	o, err = store.Open(dir, openOptions())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	requireCompactedEntry(t, o, "hub", leaves)
	for i, leaf := range leaves {
		requireEdgeProp(t, o, "hub", leaf, int64(i))
	}

	// A write after open lands on the compacted entry and is durable.
	tx := o.Store().Begin()
	if err := tx.AddEdge("hub", "d", 3); err != nil {
		t.Fatalf("AddEdge(hub, d): %v", err)
	}
	if err := tx.SetEdgeProperty("hub", "d", "w", lpg.Int64Value(3)); err != nil {
		t.Fatalf("SetEdgeProperty(hub, d): %v", err)
	}
	if err := tx.SetEdgeProperty("hub", "a", "w", lpg.Int64Value(10)); err != nil {
		t.Fatalf("SetEdgeProperty(hub, a): %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit after open: %v", err)
	}
	if d, ok := o.Graph().OutDegree("hub"); !ok || d != 4 {
		t.Fatalf("OutDegree(hub) after the write = %d (ok %v), want 4", d, ok)
	}
	requireEdgeProp(t, o, "hub", "a", 10)
	requireEdgeProp(t, o, "hub", "d", 3)
	if err := o.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The write survives a reopen, which compacts again.
	o, err = store.Open(dir, openOptions())
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	defer func() {
		if err := o.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	requireCompactedEntry(t, o, "hub", []string{"a", "b", "c", "d"})
	requireEdgeProp(t, o, "hub", "a", 10)
	requireEdgeProp(t, o, "hub", "b", 1)
	requireEdgeProp(t, o, "hub", "c", 2)
	requireEdgeProp(t, o, "hub", "d", 3)
}
