package undo

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// clrCredits is the WAL space one CLR record may need: at most three page
// blocks (a record page, its dynamic page and a space-map page; a B+tree
// leaf; a space-map page), each a full-page image at worst, the record
// header and block references, the 8-byte main data and the frame header
// (format §14.7).
const clrCredits = 3*(pagefile.PageSize+64) + 64 + 8 + wal.PagedHeaderSize

// CrashpointCLRLogged is the crashpoint (internal/crashpoint) hit after each
// CLR is logged and its ABORTING entry recorded: a rollback, by a caller or by
// the restart rollback pool, killed between two of its steps (crash battery,
// sprint 382 task 3480). A no-op without the gograph_crashinject build tag.
const CrashpointCLRLogged = "undo.rollback.clr-logged"

// CreditTaker is implemented by [CLRLogger]. A restore that takes a lock of
// its own — a key stripe, an entity stripe, a write semaphore — calls
// TakeCredits right after the lock and before its first page latch, so no
// goroutine ever waits for such a lock while holding WAL credits (the lock
// holder may itself be waiting to take credits back after a split; sprint 382
// task 3436 NOTE 4708). TakeCredits is idempotent within one rollback step.
type CreditTaker interface {
	TakeCredits(ctx context.Context) error
}

// CLRLogger logs the compensation record (CLR, format §14.5) of one rollback
// step: the page changes that restore one undo record's target, with main data
// undoNxtPtr — the next record to undo, or the TXHDR pointer when none is left
// (§15.5). It implements btree.Logger (a B+tree leaf change, LogLeaf),
// btree.CreditHolder (HeldCredits) and [CreditTaker], and logs multi-page
// changes with [CLRLogger.LogChanges].
//
// Under the active-transaction table's shard latch, taken after every page
// latch of the record and held across the append (3390 C6), the transaction's
// entry is set to ABORTING with the new undoNxtPtr, so a checkpoint never
// captures an undo-next older than a CLR it does not cover.
//
// The rollback owns its CLRLogger and hands it to one restore at a time; it
// is not safe for concurrent use.
type CLRLogger struct {
	s       *Store
	tx      *Tx
	credits wal.Credits
	main    []byte
	one     [1]pagecache.PageChange
	prec    pagecache.PageRecord
	log     pagecache.LogBuffer
	txid    uint64
	txHdr   Ptr
	undoNxt Ptr
	taken   bool // credits taken for the current step
	logged  bool // the current step's CLR is logged
	active  bool // a step is open
}

// bind attaches l to the rollback of tx.
func (l *CLRLogger) bind(tx *Tx) {
	l.s, l.tx, l.txid, l.txHdr = tx.s, tx, tx.txid, tx.txHdr
}

// Tx returns the transaction being rolled back, for a restore that appends an
// undo record before it changes anything: one that rollback ignores and that purge
// of the transaction reads (store/index, rmp #3972). The caller holds no latch and
// has not taken the credits of the step. The undo limits of a transaction and of
// the store do not apply to such a record, and undo.bin keeps pages for it (space.go); a
// full disk refuses it once they are used up. After a crash the record is either lost with the rest of the step or
// passed over, and the step runs again.
func (l *CLRLogger) Tx(ctx context.Context) (*Tx, error) {
	if !l.active || l.taken {
		return nil, fmt.Errorf("%w: undo append outside the start of a rollback step", ErrTxState)
	}
	if tx := l.tx; !tx.st.loaded { // a recovery loser: nothing has appended to its stream
		if err := l.s.loadStream(ctx, tx.st, int(tx.stream)); err != nil {
			return nil, err
		}
	}
	return l.tx, nil
}

// begin opens the step that undoes the record at ptr and whose CLR names undoNxt.
func (l *CLRLogger) begin(ptr, undoNxt Ptr) {
	l.tx.undoNxt = ptr
	l.undoNxt, l.taken, l.logged, l.active = undoNxt, false, false, true
}

// end closes the current step: the credits left are returned to the WAL, so
// nothing is held between steps (a step may wait for a stripe). It reports
// whether the step logged its CLR.
func (l *CLRLogger) end() bool {
	l.s.wal.ReleaseCredits(&l.credits)
	logged := l.logged
	l.taken, l.logged, l.active = false, false, false
	return logged
}

// TakeCredits takes the WAL credits of the step's CLR, holding no latch
// (3390 C8). It is idempotent within a step and honours ctx. It implements
// [CreditTaker].
func (l *CLRLogger) TakeCredits(ctx context.Context) error {
	if !l.active {
		return fmt.Errorf("%w: CLR credits outside a rollback step", ErrTxState)
	}
	if l.taken {
		return nil
	}
	if need := clrCredits - l.credits.Bytes(); need > 0 {
		if err := l.s.wal.AcquireCredits(ctx, &l.credits, need); err != nil {
			return err
		}
	}
	l.taken = true
	return nil
}

// HeldCredits implements btree.CreditHolder: a structure modification before
// or after the restore's leaf change yields the step's credits and takes them
// back, holding no latch. It returns nil before [CLRLogger.TakeCredits].
func (l *CLRLogger) HeldCredits() *wal.Credits {
	if !l.taken {
		return nil
	}
	return &l.credits
}

// LogLeaf implements btree.Logger: the leaf change is the CLR's only block.
func (l *CLRLogger) LogLeaf(change pagecache.PageChange) error {
	l.one[0] = change
	err := l.LogChanges(l.one[:])
	l.one[0] = pagecache.PageChange{}
	return err
}

// LogChanges logs changes — the restored pages, in latch order, each held
// exclusively by the caller with BeginChange called and the change applied —
// as the step's CLR record, and records the ABORTING entry with the step's
// undoNxtPtr in the active-transaction table. It returns an error, logging
// nothing, when no step is open, the step's credits were not taken, the step
// already logged its CLR (one CLR per undo record), or the block count is out
// of range; a WAL or table failure fail-stops the store (the caller's frames
// changed without their record).
func (l *CLRLogger) LogChanges(changes []pagecache.PageChange) error {
	switch {
	case !l.active:
		return fmt.Errorf("%w: CLR outside a rollback step", ErrTxState)
	case !l.taken:
		return fmt.Errorf("%w: CLR logged without its WAL credits", ErrTxState)
	case l.logged:
		return fmt.Errorf("%w: second CLR in one rollback step", ErrTxState)
	case len(changes) == 0 || len(changes) >= wal.MaxBlocks:
		return fmt.Errorf("%w: CLR with %d blocks", ErrInvalidRecord, len(changes))
	}
	s := l.s
	l.main = wal.AppendCLRMain(l.main[:0], uint64(l.undoNxt))
	l.prec = pagecache.PageRecord{Main: l.main, Changes: changes, TxID: l.txid, Type: wal.RecCLR}
	err := s.underATT(l.txid, func() error {
		if _, err := s.logger.LogWith(&l.credits, &l.log, &l.prec); err != nil {
			return err
		}
		return s.att.SetLocked(wal.ATTEntry{
			TxID: l.txid, TxHdrPtr: uint64(l.txHdr), LastUndoPtr: uint64(l.tx.last),
			UndoNxtPtr: uint64(l.undoNxt), State: wal.ATTAborting,
		})
	})
	l.prec = pagecache.PageRecord{}
	if err != nil {
		return s.fail(fmt.Errorf("log CLR of %#x: %w", l.txid, err))
	}
	l.logged = true
	crashpoint.Breakpoint(CrashpointCLRLogged)
	return nil
}
