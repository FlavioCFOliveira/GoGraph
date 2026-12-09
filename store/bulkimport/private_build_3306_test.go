package bulkimport

// private_build_3306_test.go — the private build of rmp #3306: the Builder
// writes its graph with versioning off and hands out a fully versioned graph.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestBuilder_PrivateBuildHandsOutAVersionedGraph(t *testing.T) {
	t.Parallel()
	b := New[float64](Options{})
	for _, k := range []string{"a", "b"} {
		if err := b.AddNode(Node{Key: k, Labels: []string{"N"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.AddEdge(Edge[float64]{Src: "a", Dst: "b", Type: "T", Properties: map[string]lpg.PropertyValue{
		"y": lpg.Int64Value(2), "x": lpg.StringValue("s"),
	}}); err != nil {
		t.Fatal(err)
	}
	if b.g.AdjList().VersionCount() != 0 {
		t.Fatal("the private build recorded adjacency versions")
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	g := b.Graph()
	hs := g.AppendEdgeHandles("a", "b", nil)
	if len(hs) != 1 {
		t.Fatalf("handles %v", hs)
	}
	if got := g.EdgeLabelsByHandle("a", "b", hs[0]); !slices.Equal(got, []string{"T"}) {
		t.Fatalf("type %v", got)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	if err := g.SetEdgePropertyByHandle("a", "b", hs[0], "y", lpg.Int64Value(3)); err != nil {
		t.Fatal(err)
	}
	if v, _ := g.ReadAt(snap).EdgePropertyByHandle("a", "b", hs[0], "y"); !isInt(v, 2) {
		t.Fatalf("a snapshot taken before the write reads %v: the published graph is not versioned", v)
	}
	if v, _ := g.EdgePropertyByHandle("a", "b", hs[0], "y"); !isInt(v, 3) {
		t.Fatalf("the write is not visible after it: %v", v)
	}
}

func isInt(v lpg.PropertyValue, want int64) bool {
	n, ok := v.Int64()
	return ok && n == want
}
