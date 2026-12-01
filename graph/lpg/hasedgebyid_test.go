package lpg_test

// hasedgebyid_test.go — rmp #2140: AdjList.HasEdgeByID answers exactly what
// ReadView.HasEdgeByID and AdjList.HasEdge answer, for every state an edge
// existence check can meet.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestAdjListHasEdgeByID_AgreesWithReadView(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		if err := g.AddNode(n); err != nil {
			t.Fatalf("AddNode %s: %v", n, err)
		}
	}
	add := func(s, d string) {
		t.Helper()
		if err := g.AddEdgeLabeled(s, d, 1, "R"); err != nil {
			t.Fatalf("AddEdgeLabeled %s->%s: %v", s, d, err)
		}
	}
	remove := func(s, d string) {
		t.Helper()
		if err := g.RemoveEdge(s, d); err != nil {
			t.Fatalf("RemoveEdge %s->%s: %v", s, d, err)
		}
	}
	add("a", "b")    // present
	add("b", "c")    // parallel pair, both kept
	add("b", "c")    //
	add("c", "d")    // parallel pair, one deleted
	add("c", "d")    //
	remove("c", "d") //
	add("d", "e")    // deleted
	remove("d", "e") //
	add("e", "e")    // self-loop
	adj := g.AdjList()
	id := func(k string) graph.NodeID {
		t.Helper()
		v, ok := adj.Mapper().Lookup(k)
		if !ok {
			t.Fatalf("%s not interned", k)
		}
		return v
	}
	unknown := adj.Mapper().MaxNodeID() + 1024

	cases := []struct {
		name     string
		src, dst graph.NodeID
		want     bool
	}{
		{"present", id("a"), id("b"), true},
		{"absent (reverse direction)", id("b"), id("a"), false},
		{"absent (no edge at all)", id("a"), id("e"), false},
		{"parallel edges", id("b"), id("c"), true},
		{"parallel edges, one deleted", id("c"), id("d"), true},
		{"deleted edge", id("d"), id("e"), false},
		{"self-loop", id("e"), id("e"), true},
		{"unknown source id", unknown, id("a"), false},
		{"unknown destination id", id("a"), unknown, false},
	}
	view := g.ReadAt(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := adj.HasEdgeByID(tc.src, tc.dst)
			if got != tc.want {
				t.Fatalf("AdjList.HasEdgeByID = %v, want %v", got, tc.want)
			}
			if rv := view.HasEdgeByID(tc.src, tc.dst); rv != got {
				t.Fatalf("AdjList.HasEdgeByID = %v but ReadView.HasEdgeByID = %v", got, rv)
			}
			s, okS := adj.Mapper().Resolve(tc.src)
			d, okD := adj.Mapper().Resolve(tc.dst)
			if okS && okD && adj.HasEdge(s, d) != got {
				t.Fatalf("AdjList.HasEdgeByID = %v but AdjList.HasEdge = %v", got, !got)
			}
		})
	}
}
