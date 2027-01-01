package csrfile_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// shapeAdj builds sh and returns its adjacency as an adjlist, the input
// csr.BuildFromAdjList takes. The shape is built into an lpg.Graph over the
// paged engine and read back through a pinned graph.View, node by node: the
// catalogue's int-keyed shapes key their nodes 0..Order-1, which the helper
// checks. The lpg.Graph is closed before it returns.
func shapeAdj(t testing.TB, sh shapegen.Shape[int, int64]) *adjlist.AdjList[int, int64] {
	t.Helper()
	ctx := context.Background()
	g, err := sh.Build(adjlist.Config{})
	if err != nil {
		t.Fatalf("%s: %v", sh.Name(), err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Errorf("%s: Close: %v", sh.Name(), err)
		}
	}()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatalf("%s: View: %v", sh.Name(), err)
	}
	defer v.Close()
	n, err := v.Order(ctx)
	if err != nil {
		t.Fatalf("%s: Order: %v", sh.Name(), err)
	}
	adj := adjlist.New[int, int64](adjlist.Config{})
	for k := range int(n) {
		if err := adj.AddNode(k); err != nil {
			t.Fatalf("%s: AddNode(%d): %v", sh.Name(), k, err)
		}
	}
	var edges uint64
	for k := range int(n) {
		for d, w := range v.Neighbours(ctx, k) {
			if d < 0 || d >= int(n) {
				t.Fatalf("%s: key %d outside 0..%d", sh.Name(), d, n-1)
			}
			if err := adj.AddEdge(k, d, w); err != nil {
				t.Fatalf("%s: AddEdge(%d, %d): %v", sh.Name(), k, d, err)
			}
			edges++
		}
	}
	if err := v.Err(); err != nil {
		t.Fatalf("%s: read: %v", sh.Name(), err)
	}
	if size, err := v.Size(ctx); err != nil || size != edges {
		t.Fatalf("%s: Size = %d (%v), read %d edges: keys are not 0..Order-1", sh.Name(), size, err, edges)
	}
	return adj
}
