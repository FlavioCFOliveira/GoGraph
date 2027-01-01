package shapegen

// graphread_test.go — the read helpers of this package's tests (sprint 382
// task 3504). Every read goes through the fallible graph contract
// (graph.GraphV2 / graph.View, D2b), never through lpg.Graph.AdjList or the
// key mapper, so the same assertions hold on the in-memory engine and on the
// store-backed paged engine. A read error fails the test.

import (
	"context"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// fataler is the part of *testing.T and *rapid.T the helpers need.
type fataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

// mustOrder returns g's node count through graph.GraphV2.Order.
func mustOrder[N comparable, W any](t fataler, g *lpg.Graph[N, W]) uint64 {
	t.Helper()
	n, err := g.Order(context.Background())
	if err != nil {
		t.Fatalf("Order: %v", err)
	}
	return n
}

// mustSize returns g's edge count through graph.GraphV2.Size.
func mustSize[N comparable, W any](t fataler, g *lpg.Graph[N, W]) uint64 {
	t.Helper()
	n, err := g.Size(context.Background())
	if err != nil {
		t.Fatalf("Size: %v", err)
	}
	return n
}

// mustHasEdge reports whether g holds an edge src → dst, through
// graph.GraphV2.HasEdge.
func mustHasEdge[N comparable, W any](t fataler, g *lpg.Graph[N, W], src, dst N) bool {
	t.Helper()
	ok, err := g.HasEdge(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("HasEdge(%v, %v): %v", src, dst, err)
	}
	return ok
}

// mustNeighbours returns n's out-neighbours with their weights, parallel
// edges included, read through one graph.View of g that is closed before the
// sequence is returned. The view's Err is checked, so a truncated iteration
// fails the test instead of passing as a shorter adjacency.
func mustNeighbours[N comparable, W any](t fataler, g *lpg.Graph[N, W], n N) iter.Seq2[N, W] {
	t.Helper()
	ctx := context.Background()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	defer v.Close()
	var (
		dsts []N
		ws   []W
	)
	for d, w := range v.Neighbours(ctx, n) {
		dsts = append(dsts, d)
		ws = append(ws, w)
	}
	if err := v.Err(); err != nil {
		t.Fatalf("Neighbours(%v): %v", n, err)
	}
	return func(yield func(N, W) bool) {
		for i := range dsts {
			if !yield(dsts[i], ws[i]) {
				return
			}
		}
	}
}

// nodeKeys returns the node keys of a catalogue graph whose keys are the
// canonical contiguous range [first, first+Order).
//
// The fallible read contract has no node enumeration (graph.View offers
// Order, Size, HasEdge and Neighbours only), so the key set is derived from
// the catalogue's key convention and then checked against the graph: every
// out-neighbour of a key in the range lies in the range, and the out-degrees
// over the range sum to Size, so no edge starts or ends outside it. An
// isolated node keyed outside the range is the one deviation this cannot see;
// the parity test proves the exact key set on the paged engine, whose key
// store is queryable.
func nodeKeys(t fataler, g *lpg.Graph[int, int64], first int) []int {
	t.Helper()
	order := mustOrder(t, g)
	keys := make([]int, 0, order)
	for i := range int(order) {
		keys = append(keys, first+i)
	}
	last := first + int(order) - 1
	var edges uint64
	for _, u := range keys {
		for v := range mustNeighbours(t, g, u) {
			if v < first || v > last {
				t.Fatalf("edge %d -> %d leaves the canonical key range [%d, %d]", u, v, first, last)
			}
			edges++
		}
	}
	if size := mustSize(t, g); edges != size {
		t.Fatalf("out-degrees over the canonical key range [%d, %d] sum to %d, Size = %d", first, last, edges, size)
	}
	return keys
}
