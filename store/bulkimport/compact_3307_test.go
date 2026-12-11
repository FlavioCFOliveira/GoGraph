package bulkimport

// compact_3307_test.go — Finish right-sizes the adjacency the build grew by
// doubling (rmp #3307).

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestBuilder_FinishLeavesNoAdjacencySlack(t *testing.T) {
	t.Parallel()
	b := New[float64](Options{})
	// Degrees 1, 3, 5 and 9 all end below a doubling boundary, so the build
	// leaves slack in every column of every entry.
	const hubs = 4
	degrees := [hubs]int{1, 3, 5, 9}
	for i := range hubs {
		if err := b.AddNode(Node{Key: fmt.Sprintf("h%d", i), Labels: []string{"H"}}); err != nil {
			t.Fatal(err)
		}
	}
	for i, d := range degrees {
		for j := range d {
			dst := fmt.Sprintf("n%d_%d", i, j)
			if err := b.AddNode(Node{Key: dst, Labels: []string{"N"}}); err != nil {
				t.Fatal(err)
			}
			if err := b.AddEdge(Edge[float64]{Src: fmt.Sprintf("h%d", i), Dst: dst, Type: "T", Properties: map[string]lpg.PropertyValue{
				"k": lpg.Int64Value(int64(j)),
			}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	g := b.Graph()
	al := g.AdjList()
	for i, d := range degrees {
		src := fmt.Sprintf("h%d", i)
		id, ok := al.Mapper().Lookup(src)
		if !ok {
			t.Fatalf("%s not interned", src)
		}
		nb, ws, hs := al.LoadEntryH(id)
		if len(nb) != d || len(ws) != d || len(hs) != d {
			t.Fatalf("%s: lengths %d/%d/%d, want %d", src, len(nb), len(ws), len(hs), d)
		}
		if cap(nb) != d || cap(ws) != d || cap(hs) != d {
			t.Fatalf("%s: capacities %d/%d/%d after Finish, want %d (no slack)", src, cap(nb), cap(ws), cap(hs), d)
		}
		// The trimmed entries still carry every relationship's type and property.
		var got []int64
		for j := range d {
			dst := fmt.Sprintf("n%d_%d", i, j)
			hh := g.AppendEdgeHandles(src, dst, nil)
			if len(hh) != 1 {
				t.Fatalf("%s->%s: handles %v", src, dst, hh)
			}
			if lb := g.EdgeLabelsByHandle(src, dst, hh[0]); !slices.Equal(lb, []string{"T"}) {
				t.Fatalf("%s->%s: type %v", src, dst, lb)
			}
			v, ok := g.EdgePropertyByHandle(src, dst, hh[0], "k")
			n, isInt := v.Int64()
			if !ok || !isInt {
				t.Fatalf("%s->%s: property %v, %v", src, dst, v, ok)
			}
			got = append(got, n)
		}
		for j := range d {
			if got[j] != int64(j) {
				t.Fatalf("%s: properties %v", src, got)
			}
		}
	}
}
