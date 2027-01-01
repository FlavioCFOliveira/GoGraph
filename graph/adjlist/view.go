package adjlist

import "github.com/FlavioCFOliveira/GoGraph/graph"

// EntryView is a consistent read of every column of one node's adjacency entry.
//
// All slices alias an immutable entry and MUST NOT be mutated. They come from
// one atomically published entry, so Handles is the same length as Neighbours,
// and so is Weights unless the graph is weightless (see [Config.Weightless]),
// in which case Weights is nil.
//
// The zero value is what a node with no outgoing edges reads as.
//
// EntryView is a plain value and safe for concurrent reads.
type EntryView[W any] struct {
	// Neighbours is the out-neighbour column.
	Neighbours []graph.NodeID
	// Weights is the parallel weight column, nil for a weightless graph.
	Weights []W
	// Handles is the parallel stable-handle column.
	Handles []uint64
}

// At names the instant a CSR build reads an [AdjList] at
// ([github.com/FlavioCFOliveira/GoGraph/graph/csr.BuildFromAdjListAsOf]).
//
// An AdjList keeps no version history, so every instant resolves to the
// current entries; At carries the reader's instant only so the CSR builder can
// pass it through unchanged.
//
// At is a plain value and safe for concurrent use.
type At struct {
	Versioned bool
	StartTS   uint64
	TxID      uint64
}

// EntryViewAsOf returns every column of id's adjacency entry for a reader at
// startTS running as txID. An AdjList keeps no version history, so the result
// is the current entry for every startTS and txID: the same columns
// [AdjList.LoadEntryH] returns, resolved from one atomic load.
//
// Safe for concurrent use.
func (a *AdjList[N, W]) EntryViewAsOf(id graph.NodeID, _, _ uint64) EntryView[W] {
	e := loadEntry[W](&a.shards[id&shardMask], uint64(id)>>shardBits)
	if e == nil {
		return EntryView[W]{}
	}
	return EntryView[W]{Neighbours: e.neighbours, Weights: e.weights, Handles: e.handles}
}
