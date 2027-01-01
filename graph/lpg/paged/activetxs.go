package paged

import (
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// activeTxs returns the active-transaction table that the undo store and recovery keep up to
// date. Its one reader is the CHECKPOINT record, from which the recovery of a crashed store learns
// what to roll back. The log of an in-memory graph keeps no record ([wal.Writer.KeepsRecords]), so
// such a graph keeps no table either (rmp #4219); c.ATT then stays empty.
func (c *Components) activeTxs() undo.ActiveTxTable {
	if !c.WAL.KeepsRecords() {
		return noActiveTxs{}
	}
	return c.ATT
}

// noActiveTxs is the active-transaction table of a store whose log keeps no record: it holds
// nothing and takes no lock.
//
// Concurrency: safe for concurrent use; it has no state.
type noActiveTxs struct{}

// LockTx implements [undo.ActiveTxTable]; it does nothing.
func (noActiveTxs) LockTx(uint64) {}

// UnlockTx implements [undo.ActiveTxTable]; it does nothing.
func (noActiveTxs) UnlockTx(uint64) {}

// SetLocked implements [undo.ActiveTxTable]; it does nothing.
func (noActiveTxs) SetLocked(wal.ATTEntry) error { return nil }

// ClearLocked implements [undo.ActiveTxTable]; it does nothing.
func (noActiveTxs) ClearLocked(uint64) {}
