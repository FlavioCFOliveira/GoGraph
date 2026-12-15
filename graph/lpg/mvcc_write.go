package lpg

import "github.com/FlavioCFOliveira/GoGraph/graph"

// CreatedNodes appends to dst the ids of the nodes this transaction CREATED —
// ids it interned first, and unborn ids it revived (keys whose only earlier
// creation aborted) — in creation order, and returns the extended slice. An id
// whose creation a statement rollback later withdrew is still listed: the key
// was bound to it, and the durable record must say so (WAL v2 step 3,
// docs/design-wal-v2.md §5.5). The zero value lists nothing.
//
// It must be called while the transaction is still open (before
// [Graph.EndVersionedTx] or the end of the bracket), because the state behind
// tx is recycled afterwards. Safe for concurrent use with writes through tx.
func (tx WriteTx) CreatedNodes(dst []graph.NodeID) []graph.NodeID {

	if tx.b == nil || tx.b.tx == nil || tx.b.ended {
		return dst
	}
	return tx.b.tx.CreatedNodes(dst)

}

// Valid reports whether tx names an open write transaction.
//
// It is false for the zero value and for a bracket opened on a graph whose
// versioning substrate is disarmed (see [Graph.disarmMVCCForTest]), where there is no
// transaction to name and every write is committed as it is made.
//
// On a graph with a storage backend it is true while the storage transaction
// is open: opened without error and not yet ended. A transaction doomed by a
// void primitive's failure ([WriteTx.Err]) is still open — it holds its
// stream and snapshot until [Graph.EndVersionedTx] rolls it back — so it stays
// valid: a caller that ends only valid transactions must still end it.
func (tx WriteTx) Valid() bool {

	return tx.b != nil && tx.b.tx != nil && !tx.b.ended

}

// StartTS returns the instant this transaction reads at: every commit at or below
// it is visible to the transaction, and no commit above it is. It is 0 for the
// zero value, which names no transaction.
//
// It exists so a caller holding a structure maintained OUTSIDE the versioned
// stores — a secondary index, which is written at commit time and read at the
// present — can prove that the structure describes this transaction's snapshot
// before trusting it as an access path (rmp #2812).
func (tx WriteTx) StartTS() uint64 {

	if tx.b == nil || tx.b.tx == nil || tx.b.ended {
		return 0
	}
	return tx.b.tx.StartTS()

}

// Err returns the serialization conflict this transaction has been doomed by, or
// nil when it is still viable. The error wraps [mvcc.ErrSerializationConflict] and
// carries the store attribution through [mvcc.Conflict].
//
// # Why an embedder needs this and cannot do without it
//
// Most primitives report a conflict by returning it, so a caller learns at the
// statement. But a conflict hit by a primitive that CANNOT return an error — a
// label removal, a property delete, any of the five per-edge side stores — is
// recorded on the transaction instead, and the only way to observe it is to ask
// (rmp #2300).
//
// [labelTx.commit] asks, which is what makes the substrate's own transactions
// safe. An embedder that drives the write bracket itself — cypher's ExplicitTx and
// its autocommit path both do — must ask too, and BEFORE it makes anything
// durable, or a transaction whose only conflicting write went through such a
// primitive commits successfully having dropped it. That is a lost update with
// nothing anywhere reporting it, and it is what rmp #2354 measured: a `REMOVE
// n:Label` that collided with a peer's uncommitted removal returned nil from the
// statement AND nil from Commit, and the label was still there afterwards.
//
// Memgraph reads the same record in the same place — Storage::Commit tests
// `transaction_.must_abort` and returns SerializationError
// (src/storage/v2/storage.cpp).
//
// Nil on the zero value, so a caller can ask unconditionally.
//
// On a graph with a storage backend it returns the failure that opened or
// ended the storage transaction — a failed begin, or a failed commit reported
// after [Graph.EndVersionedTx] — or the failure of a write through a void
// [WriteView] primitive (RemoveEdge, RemoveEdgeByHandle, RemoveAllEdgesFrom),
// which dooms the transaction: its end rolls it back and returns that failure.
// It is nil otherwise; the failure of a write that returns an error is
// returned by that write and does not doom the transaction.
func (tx WriteTx) Err() error {

	if tx.b == nil {
		return nil
	}
	return tx.b.err

}

// Abandon marks this transaction so that closing it with [Graph.EndVersionedTx]
// (or [Session.EndVersionedTx]) ABORTS it instead of publishing it: none of its
// versions ever becomes visible, it is counted in [mvcc.WriteCounts] Aborts and
// not in Commits, and a commit timestamp allocated for it is abandoned.
//
// # Why a rollback must abort rather than publish (rmp #2973)
//
// An embedder that rolls a multi-statement transaction back PHYSICALLY — the
// Cypher engine replays its undo log through the ordinary mutators — leaves the
// stored values right either way. Publishing the record, however, makes it a
// COMMIT whose instant postdates the snapshot of every transaction that began
// earlier, so first-updater-wins refuses such a transaction when it later writes
// an object the rolled-back one touched, although nothing it can see changed.
// Aborting the record is what PostgreSQL and InnoDB do on ROLLBACK, and it is
// what [Graph.endWrite] already does for a doomed transaction.
//
// # Preconditions
//
// Call it only BEFORE the transaction is closed; on a closed transaction it is
// meaningless and must not be called. Never call it on a path whose commit record
// is already DURABLE — after the WAL fsync of [Graph.AllocateCommitTS]'s instant
// — because recovery replays such a transaction as committed, and aborting it in
// memory would make the running process and a reopened one disagree.
//
// A no-op on the zero value. Not safe for concurrent use: like every other
// operation on one write transaction, it must be called from the goroutine that
// drives it.
//
// On a graph with a storage backend the storage transaction is rolled back
// when it ends, leaving nothing.
func (tx WriteTx) Abandon() {

	if tx.b != nil {
		tx.b.abandon = true
	}

}

// WriterViewOf returns the graph as write transaction tx reads it: as of the
// instant tx began, plus the versions tx has written itself.
//
// This is the form the ordinary write path must use. The snapshot comes from the
// transaction the caller was HANDED rather than from the graph's slot, so a
// concurrent writer that opened its own bracket in between cannot substitute its
// snapshot for this one — which is the whole difference rmp #2304 turns on, and
// the same lesson rmp #2301 learned one level down: reading the writer's identity
// off the graph produced a FALSE conflict between goroutines writing disjoint
// nodes (see graph/lpg/mvcc_writectx.go).
//
// A zero tx reads the present, which is the correct answer outside a transaction.
//
// Safe for concurrent use; the returned view is immutable.
//
// On a graph with a storage backend the view reads the store through the
// storage transaction tx carries, its own writes included.
func (g *Graph[N, W]) WriterViewOf(tx WriteTx) *ReadView[N, W] {

	var pv any
	var start uint64
	if tx.b != nil && tx.b.tx != nil && !tx.b.ended {
		pv, start = tx.b.tx.View(), tx.b.tx.StartTS()
	}
	return g.ReadAtBackendView(NewBackendSnapshot(start, 0, nil), pv)

}
