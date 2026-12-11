package lpg_test

// introspect_handle_3265_test.go — rmp #3265: RelationshipTypesInUse lists the
// relationship types recorded only in the handle-keyed store, which is how
// store/bulkimport and the WAL replay of a by-handle type record them.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// addTypedByHandle adds the edge src->dst and types it through the handle
// store only, exactly as store/bulkimport does, and returns its handle.
func addTypedByHandle(t *testing.T, g *lpg.Graph[string, int64], src, dst, typ string) uint64 {
	t.Helper()
	h, err := g.AddEdgeH(src, dst, 1)
	if err != nil {
		t.Fatalf("AddEdgeH(%q, %q): %v", src, dst, err)
	}
	if err := g.SetEdgeLabelByHandle(src, dst, h, typ); err != nil {
		t.Fatalf("SetEdgeLabelByHandle(%q, %q, %d, %q): %v", src, dst, h, typ, err)
	}
	return h
}

// TestRelationshipTypesInUse_HandleKeyed_3265 builds a graph typed through the
// handle store only — three types, one of them on two parallel edges and one
// on a self-loop — and requires every type to be listed; it then retires one
// type by removing its only relationship and another by removing an endpoint.
// Before the fix RelationshipTypesInUse returned [] for this graph.
func TestRelationshipTypesInUse_HandleKeyed_3265(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, int64](adjlist.Config{})
	for _, n := range []string{"p1", "p2", "city", "co"} {
		if err := g.AddNode(n); err != nil {
			t.Fatalf("AddNode(%q): %v", n, err)
		}
	}
	addTypedByHandle(t, g, "p1", "p2", "KNOWS")
	addTypedByHandle(t, g, "p1", "p2", "KNOWS")
	addTypedByHandle(t, g, "p2", "p2", "KNOWS")
	addTypedByHandle(t, g, "p1", "city", "IS_LOCATED_IN")
	work := addTypedByHandle(t, g, "p2", "co", "WORK_AT")

	if got := g.RelationshipTypesInUse(); !equalSet(got, []string{"KNOWS", "IS_LOCATED_IN", "WORK_AT"}) {
		t.Fatalf("RelationshipTypesInUse = %v, want [IS_LOCATED_IN KNOWS WORK_AT]", got)
	}

	if err := g.RemoveEdgeInstanceByHandle("p2", "co", work); err != nil {
		t.Fatalf("RemoveEdgeInstanceByHandle: %v", err)
	}
	if got := g.RelationshipTypesInUse(); !equalSet(got, []string{"KNOWS", "IS_LOCATED_IN"}) {
		t.Fatalf("after removing the WORK_AT relationship: RelationshipTypesInUse = %v, want [IS_LOCATED_IN KNOWS]", got)
	}

	if err := g.RemoveNode("city"); err != nil {
		t.Fatalf("RemoveNode(city): %v", err)
	}
	if got := g.RelationshipTypesInUse(); !equalSet(got, []string{"KNOWS"}) {
		t.Fatalf("after removing the IS_LOCATED_IN endpoint: RelationshipTypesInUse = %v, want [KNOWS]", got)
	}
}

// TestRelationshipTypesInUse_HandleWithoutSlot_3265 records a type for a handle
// no slot of the pair carries, as the WAL replay of an earlier build's frame
// may, and requires it not to be listed: no relationship bears it.
func TestRelationshipTypesInUse_HandleWithoutSlot_3265(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, int64](adjlist.Config{})
	h := addTypedByHandle(t, g, "a", "b", "LIVE")
	m := g.AdjList().Mapper()
	src, okS := m.Lookup("a")
	dst, okD := m.Lookup("b")
	if !okS || !okD {
		t.Fatal("endpoints not mapped")
	}
	if err := lpgrestore.ReplayEdgeLabelByHandle(g, src, dst, h+1000, "ORPHAN"); err != nil {
		t.Fatalf("ReplayEdgeLabelByHandle: %v", err)
	}
	if got := g.RelationshipTypesInUse(); !equalSet(got, []string{"LIVE"}) {
		t.Fatalf("RelationshipTypesInUse = %v, want [LIVE]", got)
	}
}
