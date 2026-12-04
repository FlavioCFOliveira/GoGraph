package cypher

// stmt_life.go — the statement lifecycle (rmp #3224 step 1, docs/design-statement-lifecycle.md
// Part C).
//
// A statement holds resources that outlive a single call frame: today its MVCC
// read snapshot, and for `CALL { … } IN TRANSACTIONS` (rmp #3201) the snapshot
// that drives its batches and the one its final read runs at. stmtLife is the
// one owner of such a snapshot: it opens or borrows it, validates the reads made
// through it, and releases it exactly once.
//
// The design gives the lifecycle the operator tree, the memory charge and a
// deferred-result quota unit as well; those belong to the deferral step (#3224
// step 3), which has not landed, so the type holds only what is used today.

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// stmtLife owns, or borrows, one statement's read snapshot.
//
// The zero value with g set holds no snapshot. It is a value type so that the
// read path, which keeps it on its stack, pays no allocation for it.
//
// stmtLife is NOT safe for concurrent use: it belongs to the goroutine running
// the statement.
type stmtLife struct {
	g *lpg.Graph[string, float64]
	// snap is the statement's read instant. It may be nil when versioning is
	// disarmed, which [lpg.Graph.BeginRead] reports as a nil snapshot.
	snap *lpg.Snapshot
	// owns reports that release must end snap: false for a snapshot borrowed
	// from an explicit read transaction, which releases it itself.
	owns bool
	// released makes release idempotent.
	released bool
}

// own makes l the owner of snap, which l releases.
func (l *stmtLife) own(snap *lpg.Snapshot) {
	l.snap, l.owns, l.released = snap, true, false
}

// borrow points l at snap without taking ownership; release leaves it open.
func (l *stmtLife) borrow(snap *lpg.Snapshot) {
	l.snap, l.owns, l.released = snap, false, false
}

// check validates every read made through the snapshot so far: nil proves they
// were exact, and [lpg.ErrSnapshotTooOld] means the snapshot was revoked and the
// results must be discarded ([lpg.Graph.CheckSnapshot]).
func (l *stmtLife) check() error {
	return l.g.CheckSnapshot(l.snap)
}

// release ends an owned snapshot, exactly once. Releasing a borrowed snapshot,
// or releasing twice, does nothing.
func (l *stmtLife) release() {
	if l.released {
		return
	}
	l.released = true
	if l.owns {
		l.g.EndRead(l.snap)
	}
}
