package adjlist

import (
	"testing"
	"unsafe"
)

// heapshape_test.go — the adjacency half of the per-resident-node heap-shape
// table (rmp #2650).
//
// This is one table with graph/lpg/heapshape_test.go, split only because
// adjEntry is unexported in this package and unsafe.Sizeof cannot reach across
// a package boundary. The full rationale — why the resident heap shape is gated
// at all, the B-10 measurements it guards, and the Memgraph practice it follows
// — is documented once, there.
//
// adjEntry is the single most leveraged struct in the module for resident cost:
// one lives per node that has any outgoing edge, it is the object the lock-free
// read path publishes with one atomic store, and every field in it is either a
// pointer or a slice header. Its size is therefore also its pointer-slot count
// times eight, and rmp #2650 measured both prices on this host: ~4.2 ns of mark
// time per live heap object per collection, and ~0.52 ns per pointer slot. A
// new slice header here costs three words and three pointer slots on every node
// with an edge.
func TestHeapShape_PerNode_AdjEntry(t *testing.T) {
	t.Parallel()

	// W is instantiated at float64 because that is the weight type every
	// GoGraph benchmark, example and audit fixture uses, so the number below is
	// the one the B-10 measurements actually describe. The type parameter does
	// not change the size here: every field of adjEntry is a pointer, an atomic
	// pointer or a slice header, none of which embeds a W.
	//
	// 128 since rmp #3305, which added hidx, the lazily built handle-to-slot
	// index (one atomic pointer, 8 B, one pointer slot). The resident cost did
	// not change: the runtime's size class for both 120 and 128 bytes is 128, so
	// an adjEntry occupied 128 bytes before the field too. The mark cost rose by
	// one pointer slot per entry (~0.52 ns per collection, rmp #2650). The B-10
	// figures of docs/audit-bottlenecks-2026-08-27.md §3.5 were not re-measured.
	//
	// rmp #3340 replaced hidx with idx, one atomic pointer to a lazily built
	// holder of both the handle index and the destination-ordered slot index,
	// so the size and the pointer-slot count did not change.
	const want = 128
	if got := unsafe.Sizeof(adjEntry[float64]{}); got != want {
		t.Fatalf("unsafe.Sizeof(adjEntry[float64]{}) = %d, want %d.\n"+
			"Composition: aux AuxColumn (interface, 16) + ver atomic.Pointer (8) + four "+
			"slice headers at 24 each — neighbours, weights, handles, labels — + idx "+
			"atomic.Pointer (8) = 128, of which 16 of the 16 words are pointer-bearing or "+
			"slice headers.\n"+
			"One adjEntry is live per node with outgoing edges, so a change here is a "+
			"change to the module's resident memory AND to the mark cost of every "+
			"resident graph. It needs a re-measurement of the B-10 figures in "+
			"docs/audit-bottlenecks-2026-08-27.md §3.5, not a new constant here.",
			got, want)
	}
	if got := unsafe.Alignof(adjEntry[float64]{}); got != 8 {
		t.Fatalf("unsafe.Alignof(adjEntry[float64]{}) = %d, want 8", got)
	}
}
