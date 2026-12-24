package lpg

import "github.com/FlavioCFOliveira/GoGraph/graph"

// CreatedNodes appends to dst the ids of the nodes this transaction created, in
// creation order, and returns the extended slice. The zero value and an ended
// transaction append nothing.
//
// Call it while the transaction is open, from the goroutine that drives it.
func (tx WriteTx) CreatedNodes(dst []graph.NodeID) []graph.NodeID {

	if tx.b == nil || tx.b.tx == nil || tx.b.ended {
		return dst
	}
	return tx.b.tx.CreatedNodes(dst)

}

// Valid reports whether tx names an open storage transaction: opened without
// error and not yet ended. It is false for the zero value. A transaction doomed
// by a failed write ([WriteTx.Err]) is still open until [Graph.EndVersionedTx]
// rolls it back, so it stays valid: a caller that ends only valid transactions
// must still end it.
func (tx WriteTx) Valid() bool {

	return tx.b != nil && tx.b.tx != nil && !tx.b.ended

}

// StartTS returns the instant this transaction reads at: every commit at or
// below it is visible to the transaction, and no commit above it is. It is 0
// for the zero value and for an ended transaction.
//
// A caller holding a structure maintained outside the store's versions uses it
// to check that the structure describes this transaction's snapshot before
// trusting it (rmp #2812).
func (tx WriteTx) StartTS() uint64 {

	if tx.b == nil || tx.b.tx == nil || tx.b.ended {
		return 0
	}
	return tx.b.tx.StartTS()

}

// Err returns the failure that opened or ended the storage transaction (a
// failed begin, or a failed commit reported after [Graph.EndVersionedTx]), or
// the failure of a write through a [WriteView] primitive that reports only a
// bool (RemoveEdge, RemoveEdgeByHandle, RemoveAllEdgesFrom). Such a write
// failure dooms the transaction: every later write through it is refused and
// its end rolls it back and returns that failure. Err is nil otherwise,
// including for the zero value: the failure of a write that returns an error is
// returned by that write and does not doom the transaction.
//
// An embedder that drives the write bracket itself must check Err before it
// makes anything durable.
func (tx WriteTx) Err() error {

	if tx.b == nil {
		return nil
	}
	return tx.b.err

}

// Abandon marks this transaction so that its end ([Graph.EndVersionedTx],
// [Session.EndVersionedTx], or the end of the bracket that handed it out) rolls
// it back, leaving nothing, instead of committing it.
//
// Call it before the transaction ends. It is a no-op on the zero value. It is
// not safe for concurrent use: like every other operation on one write
// transaction, it must be called from the goroutine that drives it.
func (tx WriteTx) Abandon() {

	if tx.b != nil {
		tx.b.abandon = true
	}

}

// WriterViewOf returns the graph as write transaction tx reads it: its snapshot
// plus the writes tx has made itself, read through the storage transaction tx
// carries. The zero value, or a transaction that has ended, gives a view of the
// newest committed state.
//
// A view taken before the transaction ends must not be read after it: its reads
// then find nothing, as in an empty graph, and report no error.
//
// Safe for concurrent use; the returned view is immutable.
func (g *Graph[N, W]) WriterViewOf(tx WriteTx) *ReadView[N, W] {

	var pv any
	var start uint64
	if tx.b != nil && tx.b.tx != nil && !tx.b.ended {
		pv, start = tx.b.tx.View(), tx.b.tx.StartTS()
	}
	return g.ReadAtBackendView(NewBackendSnapshot(start, 0, nil), pv)

}
