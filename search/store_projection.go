package search

// store_projection.go — the public surface shared by the store-backed entry
// points of the whole-graph (class B and C) algorithms (sprint 382 task 3467,
// catalogue need N84; decision D11a): the [Projection] selector and its error,
// and the working-state sizing helpers of this package's entry points. The run
// itself — budgeted projection, working-state reservation, release on every
// path — is internal/storeproj.Run.

import (
	"fmt"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// ErrProjection is returned by a store-backed entry point given a
// [Projection] value outside the declared constants.
var ErrProjection = storeproj.ErrProjection

// Projection selects the adjacency a store-backed whole-graph entry point
// reads when the algorithm leaves the direction convention to its caller (the
// proj argument of the store-backed centrality entry points): which CSR is
// projected from the store's relationships.
//
// A Projection is a plain value and safe for concurrent use.
type Projection uint8

const (
	// ProjectOutgoing projects each relationship as one arc from its source
	// to its target: the CSR as stored.
	ProjectOutgoing Projection = Projection(storeproj.Outgoing)
	// ProjectIncoming projects each relationship as one arc from its target
	// to its source: the reverse CSR.
	ProjectIncoming Projection = Projection(storeproj.Incoming)
	// ProjectUndirected projects each relationship as an arc in both
	// directions: the symmetric CSR. Reciprocal relationships (a→b and b→a)
	// become parallel arcs; the projection does not deduplicate them.
	ProjectUndirected Projection = Projection(storeproj.Undirected)
)

// String returns the projection's name.
func (p Projection) String() string {
	if p > ProjectUndirected {
		return fmt.Sprintf("Projection(%d)", uint8(p))
	}
	return storeproj.Projection(p).String()
}

// Element sizes of the working arrays, in bytes, for working-set sizing.
const (
	sizeInt  = 8 // int, uint64, int64, float64 and graph.NodeID on 64-bit targets
	sizeInt4 = 4 // int32, uint32
	sizeBool = 1
)

// elemSize returns the in-memory size of one T, for working-set sizing.
//
// unsafe.Sizeof is used only to size a reservation; no pointer is converted.
func elemSize[T any]() uint64 {
	var zero T
	return uint64(unsafe.Sizeof(zero))
}

// dijkstraScratch declares the working state of one single-source Dijkstra
// run over a projection of n ids and e arcs, repeated for workers concurrent
// runs: the pooled dist/parent/found state, the result copy [takeDistances]
// makes, and the lazy-deletion heap (one entry per relaxation, up to e+1,
// grown by append from an n-entry hint).
func dijkstraScratch(ws *storeproj.WorkingSet, workers, n, e, wSize, itemSize uint64) {
	per := wSize + sizeInt + sizeBool
	ws.Matrix(workers, n, 2*per)
	ws.Matrix(workers, n+2*(e+1), itemSize)
}
