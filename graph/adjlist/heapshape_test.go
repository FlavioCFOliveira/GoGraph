package adjlist

import (
	"testing"
	"unsafe"
)

// heapshape_test.go — the per-node heap shape of the adjacency builder.
//
// adjEntry is the struct with the most leverage on the builder's resident cost:
// one lives per node that has any outgoing edge, it is the object the lock-free
// read path publishes with one atomic store, and every field in it is a slice
// header. Its size is therefore also its pointer-bearing word count times eight,
// and rmp #2650 measured both prices on this host: ~4.2 ns of mark time per live
// heap object per collection, and ~0.52 ns per pointer slot. A new slice header
// here costs three words on every node with an edge.
func TestHeapShape_PerNode_AdjEntry(t *testing.T) {
	t.Parallel()

	// W is instantiated at float64, the weight type the benchmarks use. The type
	// parameter does not change the size: every field of adjEntry is a slice
	// header, none of which embeds a W.
	//
	// 72 since task 3469 retired adjlist as storage: the aux column, the version
	// pointer, the label column and the lookup-index pointer left with the old
	// in-memory engine, leaving three slice headers. The runtime's size class for
	// 72 bytes is 80, against 128 before.
	const want = 72
	if got := unsafe.Sizeof(adjEntry[float64]{}); got != want {
		t.Fatalf("unsafe.Sizeof(adjEntry[float64]{}) = %d, want %d.\n"+
			"Composition: three slice headers at 24 each — neighbours, weights, "+
			"handles — = 72, every word pointer-bearing or a slice length.\n"+
			"One adjEntry is live per node with outgoing edges, so a change here is a "+
			"change to the builder's resident memory and to its GC mark cost.",
			got, want)
	}
	if got := unsafe.Alignof(adjEntry[float64]{}); got != 8 {
		t.Fatalf("unsafe.Alignof(adjEntry[float64]{}) = %d, want 8", got)
	}
}
