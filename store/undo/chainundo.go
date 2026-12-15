package undo

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ChainUndo records the allocation of each overflow chain page in the
// transaction's undo stream (a CHAINALLOC record, format §13.3), so rollback —
// at runtime or of a crash loser — frees it. It implements the
// store/record.ChainUndo contract over a [Tx]: the chain store calls
// PrepareChainAlloc holding no latch, AppendChainAlloc holding the chain
// page's exclusive latch, then exactly one of LogChainAlloc and
// AbandonChainAlloc.
//
// A ChainUndo is owned by its transaction's goroutine, like the Tx; it is not
// safe for concurrent use.
type ChainUndo struct {
	tx *Tx
}

// ChainUndo returns the transaction's chain-allocation recorder. It does not
// allocate: the recorder lives inside the Tx and is valid until [Tx.Release].
func (tx *Tx) ChainUndo() *ChainUndo {
	tx.chain.tx = tx
	return &tx.chain
}

// PrepareChainAlloc reserves room for one CHAINALLOC record in the stream's
// tail page, linking a new undo page when needed ([Tx.Reserve]). The caller
// holds no latch and no WAL credits.
func (c *ChainUndo) PrepareChainAlloc(ctx context.Context) error {
	return c.tx.Reserve(ctx, ChainAllocBytes)
}

// AppendChainAlloc latches the undo tail exclusively (after the chain page,
// format §15.1) and appends CHAINALLOC{firstPage: PagePtr(page, 0), pageCount:
// 1} in memory ([Tx.PrepareChainAlloc], [Tx.ApplyPrepared]). On error nothing
// changed and no undo latch is held.
func (c *ChainUndo) AppendChainAlloc(ctx context.Context, page uint64) error {
	if page == 0 || page > maxPageNo {
		return fmt.Errorf("%w: chain page %d", ErrInvalidRecord, page)
	}
	// A PagePtr (§1.6) has the Ptr layout: page << 16 | offset.
	if _, err := c.tx.PrepareChainAlloc(ctx, uint64(MakePtr(page, 0)), 1); err != nil {
		return err
	}
	_, err := c.tx.ApplyPrepared()
	return err
}

// AppendRunAlloc latches the undo tail exclusively (after the dynamic page
// holding the run, format §15.1) and appends CHAINALLOC{firstPage: run,
// pageCount: 1} in memory for the head run of a packed chain (§10.5): run is
// the run's dynRef, a props.bin PagePtr whose byte offset is not 0. On error
// nothing changed and no undo latch is held.
func (c *ChainUndo) AppendRunAlloc(ctx context.Context, run uint64) error {
	if run>>16 == 0 || run>>16 > maxPageNo || run&0xFFFF == 0 {
		return fmt.Errorf("%w: chain head run %#x", ErrInvalidRecord, run)
	}
	if _, err := c.tx.PrepareChainAlloc(ctx, run, 1); err != nil {
		return err
	}
	_, err := c.tx.ApplyPrepared()
	return err
}

// LogChainAlloc logs the applied CHAINALLOC with the chain store's blocks as
// one record of type typ and releases the undo tail's latch ([Tx.LogApplied]).
func (c *ChainUndo) LogChainAlloc(cr *wal.Credits, typ wal.RecordType, main []byte, data []pagecache.PageChange) error {
	_, err := c.tx.LogApplied(cr, typ, main, data)
	return err
}

// AbandonChainAlloc abandons the applied CHAINALLOC that cannot be logged:
// the store fail-stops ([Tx.Finish]).
func (c *ChainUndo) AbandonChainAlloc(cause error) error {
	return c.tx.Finish(cause)
}
