package fixture

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
)

// parallelPair builds a two-node graph through bulkimport (the fixture
// builder) with one KNOWS edge a→b per value of since, in that order.
func parallelPair(t *testing.T, since ...int64) *lpg.Graph[string, float64] {
	t.Helper()
	b := bulkimport.New[float64](bulkimport.Options{ExpectNodes: 2})
	if err := b.AddNodes([]bulkimport.Node{{Key: "a", Labels: []string{"P"}}, {Key: "b", Labels: []string{"P"}}}); err != nil {
		t.Fatal(err)
	}
	edges := make([]bulkimport.Edge[float64], 0, len(since))
	for _, s := range since {
		edges = append(edges, bulkimport.Edge[float64]{Src: "a", Dst: "b", Type: "KNOWS",
			Properties: map[string]lpg.PropertyValue{"since": lpg.Int64Value(s)}})
	}
	if err := b.AddEdges(edges); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	return b.Graph()
}

func logical(t *testing.T, g *lpg.Graph[string, float64]) uint64 {
	t.Helper()
	v, err := Logical(g)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestLogicalDistinguishesParallelEdges (rmp #3280): fixtures that differ
// only in the multiplicity or the properties of parallel edges have different
// logical fingerprints, and the fingerprint does not depend on the order the
// parallel edges were inserted in.
func TestLogicalDistinguishesParallelEdges(t *testing.T) {
	t.Parallel()
	one, two := logical(t, parallelPair(t, 2001)), logical(t, parallelPair(t, 2001, 2001))
	if one == two {
		t.Errorf("one and two parallel KNOWS{since: 2001}: same fingerprint %d", one)
	}
	ab, cb := logical(t, parallelPair(t, 2001, 2005)), logical(t, parallelPair(t, 2003, 2005))
	if ab == cb {
		t.Errorf("parallel edges {2001, 2005} and {2003, 2005}: same fingerprint %d", ab)
	}
	if ba := logical(t, parallelPair(t, 2005, 2001)); ba != ab {
		t.Errorf("parallel edges {2001, 2005} inserted in the other order: fingerprint %d, want %d", ba, ab)
	}
}

// TestFixtureEdgesCarryHandles (rmp #3280): every edge of a built and of a
// reopened store fixture carries an edge handle, so Logical reads each
// parallel edge's own labels and properties (EdgeLabelsByHandleID) and never
// the pair-level fallback, which coalesces parallel edges. The LDBC fixture
// holds parallel KNOWS edges, so the check covers the case.
func TestFixtureEdgesCarryHandles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, err := Open(ctx, t.TempDir(), specs[0], OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(f.Close(), f.Erase()); err != nil {
			t.Error(err)
		}
	})
	adj := f.Graph().AdjList()
	var edges, zero, parallel int
	adj.Mapper().Walk(func(id graph.NodeID, _ string) bool {
		nbrs, _, hs := adj.LoadEntryH(id)
		seen := make(map[graph.NodeID]bool, len(nbrs))
		for j, d := range nbrs {
			edges++
			if j >= len(hs) || hs[j] == 0 {
				zero++
			}
			if seen[d] {
				parallel++
			}
			seen[d] = true
		}
		return true
	})
	if edges == 0 || parallel == 0 {
		t.Fatalf("fixture %s: %d edges, %d parallel; the check needs parallel edges", specs[0].Key(), edges, parallel)
	}
	if zero != 0 {
		t.Fatalf("fixture %s: %d of %d edges carry no handle", specs[0].Key(), zero, edges)
	}
}
