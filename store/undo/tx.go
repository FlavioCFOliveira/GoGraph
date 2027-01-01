package undo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// pending is the record a Prepare call latched the tail page for.
type pending struct {
	ptr     Ptr
	n       int
	frame   uint32
	purge   bool
	active  bool
	applied bool // the record is in the frame; only LogApplied or Finish may end it
}

// Tx is the undo side of one writing transaction: it holds the transaction's
// stream from [Store.Begin] to [Tx.Release], appends its records and knows its
// history-list position ([Tx.TxHdr], [Tx.Last]).
//
// A Tx is owned by the goroutine running the transaction; it is not safe for
// concurrent use. Its methods must not be called after [Tx.Release].
type Tx struct {
	s  *Store
	st *stream

	txid     uint64
	txHdr    Ptr    // the transaction's TXHDR; 0 while hdrDue
	last     Ptr    // newest record (ATT lastUndoPtr); 0 while hdrDue
	bytes    int64  // undo bytes appended
	writes   uint64 // changes logged (Writes)
	undoNxt  Ptr    // the record its rollback undoes next; 0 before the rollback (CLRLogger.Tx)
	reserved int    // bytes reserved by the last Reserve, consumed by Prepare
	pinPage  uint64
	pinFrame uint32
	stream   uint16

	pinned    bool
	hdrDue    bool // the TXHDR is not appended yet: the first record brings it ([Tx.header])
	purgeWork bool // an UPDATE carried FlagPurgeAction
	pastLimit bool // not refused for undo space ([Store.BeginPastLimit])
	committed bool

	pend       pending
	pendChange pagecache.PageChange // the applied record's tail change

	credits wal.Credits // WAL credits for the Tx's own records

	chain ChainUndo // the chain-allocation recorder (ChainUndo)

	ops     [4]wal.OpBuffer
	main    []byte
	changes []pagecache.PageChange
	prec    pagecache.PageRecord
	log     pagecache.LogBuffer
	hdr     [TxHdrBytes]byte
	rec     [MaxRecordBytes]byte
}

// The TXHDR and the largest record fit one undo page together ([Tx.ReserveHolding]).
const _ = uint(pagefile.PageSize - PageHeaderBytes - TxHdrBytes - MaxRecordBytes)

// Begin starts the undo side of the transaction txid, minted by
// mvcc.CommitStatus.Begin at the transaction's first write: it takes txid's
// stream in the undo store. It logs nothing. The transaction's TXHDR, linked to
// the stream's previous one (format §13.3), is appended and logged together with
// its first undo record (§14.5, rmp #4252), or in a TX_BEGIN record by
// [Tx.LogHeader] when a transaction without undo records commits. The caller
// holds no latch; every wait honours ctx.
//
// It fails with [ErrInvalidTxID] for a txid that is not a transaction id or
// names a stream beyond [Store.Streams], [ErrStreamHeld] when the stream's
// previous holder has not called [Tx.Release], a *[CorruptError] for a
// malformed directory entry or tail page, ctx's error, the page cache's
// errors, and the store's fail-stop error. On failure nothing was
// appended and the stream is free again.
func (s *Store) Begin(ctx context.Context, txid uint64) (*Tx, error) {
	return s.beginTx(ctx, txid, false, true)
}

// BeginAdmitted is [Store.Begin] without the wait for undo space and for purge, for a caller
// that has just found [Store.Crowded] false and holds something that others may wait for. The
// limit of the undo space holds for its records as for those of any other.
func (s *Store) BeginAdmitted(ctx context.Context, txid uint64) (*Tx, error) {
	return s.beginTx(ctx, txid, false, false)
}

// BeginPastLimit is [Store.Begin] for a transaction that takes back what a failed one
// left: it is not refused for undo space, neither here nor when it needs another page,
// as a rollback is not ([CLRLogger.Tx]). The caller writes a few records at most.
func (s *Store) BeginPastLimit(ctx context.Context, txid uint64) (*Tx, error) {
	return s.beginTx(ctx, txid, true, false)
}

// beginTx is the body of [Store.Begin] and its variants. With admit set it waits for undo space
// and for purge first.
func (s *Store) beginTx(ctx context.Context, txid uint64, pastLimit, admit bool) (*Tx, error) {
	if err := s.Err(); err != nil {
		return nil, err
	}
	if txid < mvcc.TxIDBase {
		return nil, fmt.Errorf("%w: %#x is not a transaction id", ErrInvalidTxID, txid)
	}
	si := mvcc.TxIDStream(txid)
	if si >= len(s.streams) {
		return nil, fmt.Errorf("%w: %#x names stream %d of %d", ErrInvalidTxID, txid, si, len(s.streams))
	}
	if admit {
		if err := s.admit(ctx); err != nil {
			return nil, err
		}
	}
	st := &s.streams[si]
	if !st.owner.CompareAndSwap(0, txid) {
		return nil, fmt.Errorf("%w: stream %d", ErrStreamHeld, si)
	}
	tx, ok := s.txPool.Get().(*Tx)
	if !ok {
		tx = new(Tx)
	}
	tx.s, tx.st, tx.txid, tx.stream = s, st, txid, uint16(si) //nolint:gosec // G115: si < len(streams) <= MaxStreams.
	tx.pastLimit = pastLimit
	begun := false
	defer func() {
		if !begun {
			// A panic while the stream is loaded (the store's metrics
			// backend is called on that path): give the stream back, as on
			// an error; the panic propagates (sprint 382 D653).
			tx.Release()
		}
	}()
	if err := tx.begin(ctx); err != nil {
		begun = true // released below; the deferred release must not run twice
		tx.Release()
		return nil, err
	}
	begun = true
	return tx, nil
}

// begin loads the stream, and leaves the TXHDR to the first record.
func (tx *Tx) begin(ctx context.Context) error {
	if st := tx.st; !st.loaded {
		if err := tx.s.loadStream(ctx, st, int(tx.stream)); err != nil {
			return err
		}
	}
	tx.hdrDue, tx.bytes, tx.writes = true, TxHdrBytes, 0
	return nil
}

// header encodes the TXHDR for offset off of the tail page and adds to ops what appends it:
// the APPEND and, for the first TXHDR of the page, the PUT of firstTxHdrOff.
func (tx *Tx) header(ops *wal.OpBuffer, off uint16) (hdr []byte, first bool) {
	st := tx.st
	hdr, first = encodeTxHdr(tx.hdr[:0], tx.txid, 0, st.lastTxHdr, TxActive, 0), !st.hasTxHdr
	ops.Append(hdr)
	if first {
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], off)
		ops.Put(offFirstTxHdr, b[:])
	}
	return hdr, first
}

// headerDone notes that the TXHDR is logged at ptr.
func (tx *Tx) headerDone(ptr Ptr) {
	st := tx.st
	st.lower += TxHdrBytes
	st.hasTxHdr, st.lastTxHdr = true, ptr
	tx.txHdr, tx.last, tx.hdrDue = ptr, ptr, false
	c := tx.s.counts.of(tx.stream)
	c.appended(TxHdrBytes)
	c.transactions.Add(1)
}

// LogHeader appends the transaction's TXHDR and logs it in a TX_BEGIN record of its own (format
// §14.5), unless a record of the transaction has brought it. It is for a transaction that commits
// without an undo record, one that only made tokens: the COMMIT record changes a TXHDR. It may link a
// new undo page into the stream first (UNDO_PAGE_INIT). The caller holds no latch; every wait honours ctx. It fails
// with [ErrTxState] while a record is prepared or after commit, and with the errors of [Tx.Reserve].
func (tx *Tx) LogHeader(ctx context.Context) error {
	if err := tx.canPrepare(); err != nil {
		return err
	}
	if !tx.hdrDue {
		return nil
	}
	s, st := tx.s, tx.st
	if err := tx.ensureSpace(ctx, TxHdrBytes); err != nil {
		return err
	}
	if err := tx.takeCredits(ctx, 0); err != nil {
		return err
	}
	defer tx.dropCredits()
	f, err := tx.latchTail(ctx)
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(f)
	off := st.lower
	ptr := MakePtr(st.tailPage, off)
	ops := &tx.ops[0]
	s.logger.ResetOps(ops)
	rec, first := tx.header(ops, off)
	ob, err := ops.Bytes()
	if err != nil {
		return err
	}
	tx.main = wal.AppendTxBeginMain(tx.main[:0], wal.TxBeginMain{TxHdrPtr: uint64(ptr), Stream: tx.stream})
	tx.changes = append(tx.changes[:0], pagecache.PageChange{Ops: ob, Frame: f})
	s.logger.BeginChange(f)
	s.applyAppend(f, off, rec, first)
	// The ATT shard after the undo latch, across the append (3390 C6).
	err = s.underATT(tx.txid, func() error {
		if _, err := tx.logRecord(&tx.credits, wal.RecTxBegin); err != nil {
			return err
		}
		return s.att.SetLocked(wal.ATTEntry{TxID: tx.txid, TxHdrPtr: uint64(ptr), LastUndoPtr: uint64(ptr), State: wal.ATTActive})
	})
	if err != nil {
		return s.fail(fmt.Errorf("log TX_BEGIN of %#x: %w", tx.txid, err))
	}
	tx.headerDone(ptr)
	return nil
}

// underATT runs fn while it holds txid's shard of the active-transaction table,
// and releases the shard also when fn panics.
func (s *Store) underATT(txid uint64, fn func() error) error {
	s.att.LockTx(txid)
	defer s.att.UnlockTx(txid)
	return fn()
}

// TxID returns the transaction id.
func (tx *Tx) TxID() uint64 { return tx.txid }

// Stream returns the undo stream the transaction holds.
func (tx *Tx) Stream() int { return int(tx.stream) }

// TxHdr returns the pointer of the transaction's TXHDR, 0 before its first undo record.
func (tx *Tx) TxHdr() Ptr { return tx.txHdr }

// Last returns the pointer of the transaction's newest undo record, 0 before the
// first: the lastUndoPtr of its active-transaction
// table entry and the start of its rollback (format §14.6, §15.5).
func (tx *Tx) Last() Ptr { return tx.last }

// Writes returns the number of changes the transaction has logged: one for each
// undo record, its TXHDR excepted, and one for each [Tx.LogOverwrite]. A caller
// that finds it unchanged after a failed operation knows that the operation
// logged nothing.
func (tx *Tx) Writes() uint64 { return tx.writes }

// Bytes returns the undo bytes the transaction has appended, its TXHDR included from the begin on.
func (tx *Tx) Bytes() int64 { return tx.bytes }

// usable reports whether tx may append.
func (tx *Tx) usable() error {
	if tx.s == nil || tx.committed {
		return ErrTxState
	}
	return tx.s.Err()
}

// Reserve secures, before the caller takes a data page's exclusive latch, at
// least n bytes of free space in the stream's tail page for the next record,
// linking a new undo page into the stream when the tail has less (one
// UNDO_PAGE_INIT record), and pins the tail page (3390 C8; format §15.1). n is
// an upper bound of the record the caller is about to prepare —
// [UpdateBytes], [IndexInsertBytes], [IndexBitBytes], [ChainAllocBytes] — at
// most [MaxRecordBytes]; a caller that cannot bound its record passes
// MaxRecordBytes. One reservation covers one record, and for the first record of the
// transaction its TXHDR too, which must lie on the same page.
//
// The caller holds no latch; every wait honours ctx. It fails with
// [ErrInvalidRecord] for n out of range, [ErrTxUndoLimit] when n would push the
// transaction past [Config.MaxTxUndoBytes], [ErrTxState] while a record is
// prepared or after commit, and with the errors of the page cache, the
// allocator and the store's fail-stop state.
func (tx *Tx) Reserve(ctx context.Context, n int) error {
	return tx.ReserveHolding(ctx, n, nil)
}

// ReserveHolding is [Tx.Reserve] for a caller that already holds WAL credits
// in held (taken for its own record, holding no latch). When the reservation
// must link a new undo page, whose UNDO_PAGE_INIT record takes the Tx's own
// credits, held is first returned to the WAL and the same amount is taken back
// after the link, holding no latch at either point: no goroutine asks the WAL
// for credits while it holds credits (sprint 382 task 3436, FINDING 4652).
// When no page is linked, held is untouched. A nil or empty held is Reserve.
// Errors are those of Reserve and of wal.Writer.AcquireCredits; after an
// error held may be empty.
func (tx *Tx) ReserveHolding(ctx context.Context, n int, held *wal.Credits) error {
	if err := tx.usable(); err != nil {
		return err
	}
	if tx.pend.active {
		return ErrTxState
	}
	if n < FrameBytes || n > MaxRecordBytes {
		return fmt.Errorf("%w: reservation of %d bytes", ErrInvalidRecord, n)
	}
	if tx.bytes+int64(n) > tx.s.maxTxBytes && tx.undoNxt.IsNull() {
		return ErrTxUndoLimit
	}
	space := n
	if tx.hdrDue {
		space += TxHdrBytes
	}
	var yielded int64
	if held != nil && tx.needsLink(space) {
		if yielded = held.Bytes(); yielded > 0 {
			tx.s.wal.ReleaseCredits(held)
		}
	}
	if err := tx.ensureSpace(ctx, space); err != nil {
		return err
	}
	if yielded > 0 {
		if err := tx.s.wal.AcquireCredits(ctx, held, yielded); err != nil {
			return err
		}
	}
	if err := tx.pinTail(ctx); err != nil {
		return err
	}
	tx.reserved = n
	return nil
}

// needsLink reports whether a record of n bytes needs a new tail page.
func (tx *Tx) needsLink(n int) bool {
	st := tx.st
	return st.tailPage == 0 || pagefile.PageSize-int(st.lower) < n
}

// ensureSpace links a new tail page when the tail has fewer than n free bytes.
func (tx *Tx) ensureSpace(ctx context.Context, n int) error {
	if !tx.needsLink(n) {
		return nil
	}
	if tx.s.overSpace() && tx.undoNxt.IsNull() && !tx.pastLimit {
		// An in-flight writer that needs a new undo page past the limit is
		// refused; it rolls back, which is not refused the little it needs
		// ([CLRLogger.Tx]).
		return tx.s.spaceErr()
	}
	keep := tx.s.reserve
	if !tx.undoNxt.IsNull() {
		keep = 0 // a rollback
	}
	_, err := tx.s.alloc.AllocKeep(ctx, uint32(tx.stream), keep, func(al pagefile.Allocation) error {
		return tx.linkPage(ctx, al)
	})
	if err == nil {
		// Counted once the allocation is committed and the stream's state
		// updated, outside the allocator's callback: a panic raised by the
		// metrics backend leaves the allocator, the stream and the linked
		// page consistent (sprint 382 D653).
		metrics.IncCounter("undo.pages.allocated", 1)
	}
	return err
}

// pinTail pins the tail page's frame so it stays resident until the record is
// prepared. A saturated pin count leaves it unpinned: the latch path re-faults
// the page if it was evicted meanwhile.
func (tx *Tx) pinTail(ctx context.Context) error {
	s, page := tx.s, tx.st.tailPage
	if tx.pinned && tx.pinPage == page {
		return nil
	}
	tx.unpin()
	f, err := s.pager.Fault(ctx, pagefile.FileKindUndo, page)
	if err != nil {
		return err
	}
	if !s.frames.Pin(f) {
		return nil
	}
	if s.frames.Binding(f) != pagecache.MakeBinding(undoFile, page) {
		s.frames.Unpin(f)
		return nil
	}
	tx.pinned, tx.pinFrame, tx.pinPage = true, f, page
	return nil
}

// unpin drops the tail-page pin, if any.
func (tx *Tx) unpin() {
	if tx.pinned {
		tx.s.frames.Unpin(tx.pinFrame)
		tx.pinned = false
	}
}

// latchTail takes the exclusive latch of the stream's tail page and checks that
// the page is the stream's tail as the stream state describes it.
func (tx *Tx) latchTail(ctx context.Context) (uint32, error) {
	s, st := tx.s, tx.st
	f, err := s.latchX(ctx, st.tailPage)
	if err != nil {
		return pagecache.UnmappedFrame, err
	}
	ok := false
	defer func() {
		if !ok {
			s.frames.ExclusiveRelease(f)
		}
	}()
	if err := tx.checkTail(f); err != nil {
		return pagecache.UnmappedFrame, s.fail(err)
	}
	ok = true
	return f, nil
}

// checkTail validates the header of the tail page held exclusively in frame f
// against the stream state.
func (tx *Tx) checkTail(f uint32) error {
	st := tx.st
	var hdr [8]uint64
	tx.s.arena.CopyWords(f, 0, hdr[:])
	pi := DecodePageInfo(&hdr)
	if err := pi.Validate(st.tailPage); err != nil {
		return err
	}
	if pi.Stream != uint32(tx.stream) || pi.Next != 0 || pi.Header.Lower != st.lower || pi.Seq != st.tailSeq ||
		(pi.FirstTxHdrOff != 0) != st.hasTxHdr {
		return corruptPage(st.tailPage, "undo tail page disagrees with its stream state")
	}
	return nil
}

// canPrepare reports whether tx may prepare a record now.
func (tx *Tx) canPrepare() error {
	if err := tx.usable(); err != nil {
		return err
	}
	if tx.pend.active {
		return ErrTxState
	}
	return nil
}

// PrepareUpdate prepares u as the transaction's next undo record. The caller
// holds the exclusive latch of the data page it is about to change (latch
// order: data page, then undo page; 3390 C5) and reserved space with
// [Tx.Reserve]. PrepareUpdate takes the tail page's exclusive latch, encodes
// the record and returns its pointer, which the caller stores as undoPtr in the
// new version's record header (format §7.1); it changes no page. The caller
// then applies its data change and calls [Tx.LogWrite], or [Tx.Cancel] to
// abandon the record.
//
// It fails with [ErrInvalidRecord] for a record the format forbids,
// [ErrNotReserved] for a record larger than the reservation, [ErrTxUndoLimit],
// [ErrTxState] when a record is already prepared, ctx's error, and the store's
// fail-stop error. On failure no latch is held.
func (tx *Tx) PrepareUpdate(ctx context.Context, u *Update) (Ptr, error) {
	if err := tx.canPrepare(); err != nil {
		return 0, err
	}
	n, err := checkUpdate(u)
	if err != nil {
		return 0, err
	}
	encodeUpdate(tx.rec[:0], tx.txid, u, n)
	return tx.prepare(ctx, n, u.Flags&FlagPurgeAction != 0)
}

// PrepareIndexInsert prepares an IDXINS record: the index entry key of tree
// treeID did not exist and the transaction inserts it; rollback deletes it
// (format §13.3). Protocol and errors are those of [Tx.PrepareUpdate].
func (tx *Tx) PrepareIndexInsert(ctx context.Context, treeID uint32, key []byte) (Ptr, error) {
	if err := tx.canPrepare(); err != nil {
		return 0, err
	}
	n, err := checkIndexInsert(treeID, key)
	if err != nil {
		return 0, err
	}
	encodeIndexInsert(tx.rec[:0], tx.txid, treeID, key, n)
	return tx.prepare(ctx, n, false)
}

// PrepareIndexBit prepares an IDXBIT record: bit of the token-index bitset
// keyed (w0, w1) in tree treeID flipped from 0 to 1; rollback clears it
// (format §13.3). Protocol and errors are those of [Tx.PrepareUpdate].
func (tx *Tx) PrepareIndexBit(ctx context.Context, treeID uint32, bit uint8, w0, w1 uint64) (Ptr, error) {
	if err := tx.canPrepare(); err != nil {
		return 0, err
	}
	if err := checkIndexBit(treeID, bit); err != nil {
		return 0, err
	}
	encodeIndexBit(tx.rec[:0], tx.txid, treeID, bit, w0, w1)
	return tx.prepare(ctx, IndexBitBytes, false)
}

// PrepareChainAlloc prepares a CHAINALLOC record: the transaction allocated an
// overflow chain of pages pages starting at first (a props.bin PagePtr,
// format §1.6); rollback frees it, purge of a committed transaction ignores it
// (format §13.3). It is appended before the chain pages are written; the WRITE
// record that logs it may carry no data block. Protocol and errors are those
// of [Tx.PrepareUpdate].
func (tx *Tx) PrepareChainAlloc(ctx context.Context, first uint64, pages uint32) (Ptr, error) {
	if err := tx.canPrepare(); err != nil {
		return 0, err
	}
	if err := checkChainAlloc(first, pages); err != nil {
		return 0, err
	}
	encodeChainAlloc(tx.rec[:0], tx.txid, first, pages)
	return tx.prepare(ctx, ChainAllocBytes, false)
}

// prepare latches the tail for the n-byte record encoded in tx.rec.
func (tx *Tx) prepare(ctx context.Context, n int, purge bool) (Ptr, error) {
	st := tx.st
	off := int(st.lower)
	if tx.hdrDue {
		off += TxHdrBytes // the TXHDR goes before it
	}
	if n > tx.reserved || st.tailPage == 0 || pagefile.PageSize-off < n {
		return 0, fmt.Errorf("%w: record of %d bytes, %d reserved", ErrNotReserved, n, tx.reserved)
	}
	if tx.bytes+int64(n) > tx.s.maxTxBytes && tx.undoNxt.IsNull() {
		return 0, ErrTxUndoLimit
	}
	f, err := tx.latchTail(ctx)
	if err != nil {
		return 0, err
	}
	p := MakePtr(st.tailPage, uint16(off)) //nolint:gosec // G115: off < PageSize, checked above.
	tx.pend = pending{ptr: p, n: n, frame: f, purge: purge, active: true}
	tx.reserved = 0
	return p, nil
}

// LogWrite appends the prepared undo record to the tail page and logs one
// WRITE record (format §14.5) whose blocks are data — the caller's data-page
// changes, in latch order, each with its op stream — followed by the undo tail
// page, with main data (cid, undoPtr). The first record of the transaction also
// appends its TXHDR, right before the undo record: that begins the transaction in the log. It returns the record's LSN, which is
// then the page LSN of every page in the record, and releases the tail page's
// latch. The caller holds the exclusive latch of every data page in data, has
// called pagecache.PageLogger.BeginChange on each and applied its change, and
// releases those latches after LogWrite returns (format §15.1). c holds the
// WAL credits the caller took for this record with wal.Writer.AcquireCredits
// before it latched any page (3390 C8), so the append never waits on WAL I/O
// under the latches; a nil c appends without credits and may wait.
//
// It fails with [ErrTxState] when no record is prepared and with
// [ErrInvalidRecord] for more blocks than a record holds; the prepared record
// is then cancelled and nothing changed. A WAL failure after the undo page
// changed fail-stops the store: the caller must treat its own data changes as
// unlogged and fail-stop too.
func (tx *Tx) LogWrite(c *wal.Credits, data []pagecache.PageChange, cid uint32) (int64, error) {
	if tx.s == nil || !tx.pend.active || tx.pend.applied {
		return 0, ErrTxState
	}
	if len(data) >= wal.MaxBlocks {
		tx.Cancel()
		return 0, fmt.Errorf("%w: WRITE record with %d data blocks", ErrInvalidRecord, len(data))
	}
	p := tx.pend
	if _, err := tx.ApplyPrepared(); err != nil {
		return 0, err
	}
	tx.main = wal.AppendWriteMain(tx.main[:0], wal.WriteMain{UndoPtr: uint64(p.ptr), CID: cid})
	return tx.LogApplied(c, wal.RecWrite, tx.main, data)
}

// LogOverwrite logs one WRITE record (format §14.5) whose blocks are data
// only — the caller's data-page changes, in latch order — and that appends no
// undo record: the in-place rewrite of a version this transaction already
// wrote in the same statement (same txid and cid), whose undo record keeps the
// before-image every reader and rollback needs (sprint decision D570). Its
// main data carries cid and the transaction's newest undo record ([Tx.Last]),
// so recovery's analysis keeps the transaction's chain head unchanged; the
// active-transaction table is not touched, because the head did not move.
// The caller holds the exclusive latch of every page in data, has called
// pagecache.PageLogger.BeginChange on each and applied its change, and c holds
// the WAL credits it took before latching (a nil c appends without credits).
//
// It fails with [ErrTxState] while a record is prepared or before the
// transaction wrote any undo record, and with [ErrInvalidRecord] for no block
// or more blocks than a record holds; nothing was logged then. A WAL failure
// fail-stops the store: the caller must treat its data changes as unlogged and
// fail-stop too.
func (tx *Tx) LogOverwrite(c *wal.Credits, data []pagecache.PageChange, cid uint32) (int64, error) {
	if tx.s == nil || tx.pend.active || tx.last.IsNull() {
		return 0, ErrTxState
	}
	if len(data) == 0 || len(data) >= wal.MaxBlocks {
		return 0, fmt.Errorf("%w: undo-less WRITE record with %d data blocks", ErrInvalidRecord, len(data))
	}
	tx.changes = append(tx.changes[:0], data...)
	tx.main = wal.AppendWriteMain(tx.main[:0], wal.WriteMain{UndoPtr: uint64(tx.last), CID: cid})
	lsn, err := tx.logRecord(c, wal.RecWrite)
	if err != nil {
		return 0, tx.s.fail(fmt.Errorf("log undo-less WRITE of %#x: %w", tx.txid, err))
	}
	tx.writes++
	tx.s.counts.of(tx.stream).overwrites.Add(1)
	return lsn, nil
}

// LogApplied logs the record applied by [Tx.ApplyPrepared] as one WAL record
// of type typ with main data main whose blocks are data — the caller's page
// changes, in latch order — followed by the undo tail page's change, then
// ends it: the tail latch is released and, on success, the record becomes
// the transaction's newest ([Tx.Last]). It returns the record's LSN. The
// caller holds every page latch of the record (data pages, then the undo
// tail, then space maps) and c holds the WAL credits it took before latching
// (3390 C8); a nil c appends without credits and may wait. main may alias the
// Tx's own buffer.
//
// Under the ATT shard latch, taken after every page latch and held across the
// append (3390 C6), the active-transaction table records the new chain head,
// so a fuzzy checkpoint never captures a head older than a record it does not
// cover. A WAL failure fail-stops the store (the undo page changed); the
// caller must treat its own data changes as unlogged and fail-stop too.
// It fails with [ErrTxState] when no applied record is pending and with
// [ErrInvalidRecord] for more blocks than a record holds (fail-stop: the
// applied record cannot be logged).
func (tx *Tx) LogApplied(c *wal.Credits, typ wal.RecordType, main []byte, data []pagecache.PageChange) (int64, error) {
	if tx.s == nil || !tx.pend.active || !tx.pend.applied {
		return 0, ErrTxState
	}
	s, p := tx.s, tx.pend
	if len(data) >= wal.MaxBlocks {
		return 0, tx.finish(fmt.Errorf("%w: record with %d data blocks", ErrInvalidRecord, len(data)))
	}
	undoChange := tx.pendChange
	tx.changes = append(append(tx.changes[:0], data...), undoChange)
	if len(main) == 0 || len(tx.main) == 0 || &main[0] != &tx.main[0] {
		tx.main = append(tx.main[:0], main...) // main is the caller's buffer
	} else {
		tx.main = main
	}
	var lsn int64
	err := s.underATT(tx.txid, func() (err error) {
		if lsn, err = tx.logRecord(c, typ); err != nil {
			return err
		}
		e := wal.ATTEntry{TxID: tx.txid, TxHdrPtr: uint64(tx.txHdr), LastUndoPtr: uint64(p.ptr), State: wal.ATTActive}
		if !tx.undoNxt.IsNull() {
			e.UndoNxtPtr, e.State = uint64(tx.undoNxt), wal.ATTAborting
		}
		return s.att.SetLocked(e)
	})
	if err != nil {
		err = fmt.Errorf("log record type %d of %#x: %w", typ, tx.txid, err)
	}
	if ferr := tx.finish(err); ferr != nil {
		return 0, ferr
	}
	return lsn, nil
}

// ApplyPrepared appends the prepared record to the tail page in memory —
// pagecache.PageLogger.BeginChange on the tail frame, then the bytes, lower
// and itemCount that the APPEND op redoes — and returns the tail page's change
// (one APPEND op, after that of the TXHDR for the transaction's first record), for a record that is not a WRITE, such as the chain-page
// record of an overflow write that carries a CHAINALLOC (store/record
// ChainUndo). The tail latch stays held: the caller latches the rest of the
// record's pages (space maps) and logs it with [Tx.LogApplied], or, when it
// cannot, abandons it with [Tx.Finish] (fail-stop). [Tx.LogWrite] is
// ApplyPrepared then LogApplied of one WRITE record.
//
// It fails with [ErrTxState] when no record is prepared or it was already
// applied, and with the store's fail-stop error; the prepared record is then
// cancelled and nothing changed. The returned change's Ops alias the Tx and
// stay valid until its next call.
func (tx *Tx) ApplyPrepared() (pagecache.PageChange, error) {
	if tx.s == nil || !tx.pend.active || tx.pend.applied {
		return pagecache.PageChange{}, ErrTxState
	}
	s, p := tx.s, tx.pend
	if err := s.Err(); err != nil {
		tx.Cancel()
		return pagecache.PageChange{}, err
	}
	rec := tx.rec[:p.n]
	ops := &tx.ops[0]
	s.logger.ResetOps(ops)
	var (
		hdr   []byte
		first bool
		at    = tx.st.lower
	)
	if tx.hdrDue {
		hdr, first = tx.header(ops, at)
	}
	ops.Append(rec)
	ob, err := ops.Bytes()
	if err != nil {
		tx.Cancel()
		return pagecache.PageChange{}, err
	}
	s.logger.BeginChange(p.frame)
	if hdr != nil {
		s.applyAppend(p.frame, at, hdr, first)
		tx.headerDone(MakePtr(p.ptr.Page(), at)) // a failure to log it from here on stops the store
	}
	s.applyAppend(p.frame, p.ptr.Offset(), rec, false)
	tx.pend.applied = true
	tx.pendChange = pagecache.PageChange{Ops: ob, Frame: p.frame}
	return tx.pendChange, nil
}

// Finish abandons an applied record (see [Tx.ApplyPrepared]) that cannot be
// logged, for cause: the undo page changed in memory without its WAL record,
// so the store fail-stops; Finish releases the tail page's latch and returns
// the store's error. An applied record is logged only through
// [Tx.LogApplied], which maintains the active-transaction table under its
// latch protocol. Finish returns [ErrTxState] when no applied record is
// pending or cause is nil.
func (tx *Tx) Finish(cause error) error {
	if cause == nil {
		return ErrTxState
	}
	return tx.finish(cause)
}

// finish ends an applied record: it releases the tail page's latch and, when
// logErr is nil, makes the record the transaction's newest ([Tx.Last]); a
// non-nil logErr fail-stops the store.
func (tx *Tx) finish(logErr error) error {
	if tx.s == nil || !tx.pend.active || !tx.pend.applied {
		return ErrTxState
	}
	s, p := tx.s, tx.pend
	s.frames.ExclusiveRelease(p.frame)
	tx.pend = pending{}
	if logErr != nil {
		return s.fail(logErr)
	}
	tx.st.lower += uint16(p.n) //nolint:gosec // G115: p.n <= free space of the page.
	tx.last = p.ptr
	tx.writes++
	tx.bytes += int64(p.n)
	if p.purge {
		tx.purgeWork = true
	}
	s.counts.of(tx.stream).appended(p.n)
	return nil
}

// Cancel abandons the prepared record, if any, before it is applied: the tail
// page's latch is released with nothing changed and the reservation stays
// available to the next Prepare. An applied record is ended only by
// [Tx.LogApplied] or [Tx.Finish].
func (tx *Tx) Cancel() {
	if tx.s == nil || !tx.pend.active || tx.pend.applied {
		return
	}
	tx.s.frames.ExclusiveRelease(tx.pend.frame)
	tx.reserved = tx.pend.n
	tx.pend = pending{}
}

// LogCommit marks the transaction's TXHDR, which [Tx.LogHeader] appends when no record has, committed at commitTS — state
// COMMITTED, the commit timestamp and, when any UPDATE carried
// [FlagPurgeAction], txFlags HAS_PURGE_WORK — and logs it as the COMMIT record
// (format §14.5), whose main data carries commitTS, the TXHDR pointer and the
// commit path's count-store deltas. It returns the record's LSN; the commit
// path then makes it durable (SyncGroup) and publishes the commit in the
// commit-status table (format §15.4). The caller holds no latch. After
// LogCommit the transaction appends nothing more.
//
// A record above half of the WAL buffer is written to the log by LogCommit
// itself, and every other commit waits for the end of that write. ctx is not
// observed while the record is written. When the disk has no space for such a
// record, LogCommit returns an error that wraps pagefile.ErrDiskFull; nothing is
// logged, and the transaction can be rolled back.
//
// It fails with [ErrInvalidRecord] for a commit timestamp outside
// [1, mvcc.TxIDBase) or deltas that do not fit a frame, [ErrTxState] while a
// record is prepared or after commit, a *[CorruptError] when the TXHDR is not
// this transaction's ACTIVE TXHDR, ctx's error, and the store's fail-stop error
// (a WAL failure after the TXHDR page changed fail-stops it).
func (tx *Tx) LogCommit(ctx context.Context, commitTS uint64, deltas []wal.CountDelta) (int64, error) {
	if err := tx.canPrepare(); err != nil {
		return 0, err
	}
	if commitTS == 0 || commitTS >= mvcc.TxIDBase {
		return 0, fmt.Errorf("%w: commit timestamp %d", ErrInvalidRecord, commitTS)
	}
	if err := tx.LogHeader(ctx); err != nil {
		return 0, err
	}
	var flags uint8
	if tx.purgeWork {
		flags = TxFlagHasPurgeWork
	}
	main, err := wal.AppendCommitMain(tx.main[:0], wal.CommitMain{Deltas: deltas, CommitTS: commitTS, TxHdrPtr: uint64(tx.txHdr)})
	if err != nil {
		return 0, err
	}
	tx.main = main
	lsn, err := tx.logTxHdrState(ctx, wal.RecCommit, TxCommitted, commitTS, flags)
	if cap(tx.main) > maxRetainedMain {
		tx.main = nil // it must not stay with the pooled transaction
	}
	if err != nil {
		return 0, err
	}
	tx.committed = true
	tx.s.counts.of(tx.stream).commits.Add(1)
	return lsn, nil
}

// logTxHdrState sets the state, commit timestamp and txFlags of the
// transaction's ACTIVE TXHDR under its page's exclusive latch and logs the
// change as one record of type typ with main data tx.main. COMMIT uses it now;
// the END of a rollback (task 3427) uses it with TxRolledBack.
func (tx *Tx) logTxHdrState(ctx context.Context, typ wal.RecordType, state TxState, commitTS uint64, flags uint8) (int64, error) {
	s := tx.s
	off := int(tx.txHdr.Offset())
	ops := &tx.ops[0]
	s.logger.ResetOps(ops)
	var tb [8]byte
	binary.LittleEndian.PutUint64(tb[:], commitTS)
	ops.Put(uint16(off+16), tb[:]) //nolint:gosec // G115: off < PageSize - 48.
	sb := [2]byte{byte(state), flags}
	ops.Put(uint16(off+32), sb[:]) //nolint:gosec // G115: off < PageSize - 48.
	ob, err := ops.Bytes()
	if err != nil {
		return 0, err
	}
	// Credits for the whole record while they can be taken in advance. A larger
	// COMMIT (above half of the WAL buffer) takes them for its page part only and
	// is written directly, or waits for the log to be written: both wait for
	// nothing that needs a latch (store/wal, insert_v5.go), and the latches held
	// here are the transaction's own undo page and its ATT shard.
	err = tx.takeCredits(ctx, int64(len(tx.main)))
	if errors.Is(err, wal.ErrCreditsTooLarge) {
		err = tx.takeCredits(ctx, 0)
	}
	if err != nil {
		return 0, err
	}
	defer tx.dropCredits()
	f, err := s.latchX(ctx, tx.txHdr.Page())
	if err != nil {
		return 0, err
	}
	if err := tx.checkActiveTxHdr(f, off); err != nil {
		s.frames.ExclusiveRelease(f)
		return 0, s.fail(err)
	}
	words := s.arena.Words(f)
	base := off / 8
	tx.changes = append(tx.changes[:0], pagecache.PageChange{Ops: ob, Frame: f})
	s.logger.BeginChange(f)
	oldTS, oldState := atomic.LoadUint64(&words[base+2]), atomic.LoadUint64(&words[base+4])
	atomic.StoreUint64(&words[base+2], commitTS)
	atomic.StoreUint64(&words[base+4], uint64(state)|uint64(flags)<<8)
	// The record ends the transaction: its ATT entry goes, under the shard
	// latch held across the append (3390 C6).
	s.att.LockTx(tx.txid)
	logged := false
	defer func() {
		if logged {
			return
		}
		// A panic before the record's LSN came back (the WAL append calls
		// the store's metrics backend), sprint 382 D653. The change is
		// reverted under the latch: the page LSN was not stamped, so the
		// frame then matches the log whether or not the record was
		// appended — an appended one is redone over it — and a write-back
		// cannot persist a change the log lacks. The store fail-stops, as
		// on a failed append, and the latch and the shard lock are released
		// so that no later operation (Close's checkpoint among them) waits
		// on them for ever. The panic propagates.
		atomic.StoreUint64(&words[base+2], oldTS)
		atomic.StoreUint64(&words[base+4], oldState)
		_ = s.fail(fmt.Errorf("log TXHDR state %d of %#x: panic before the record was logged", state, tx.txid)) // recorded as the store's fail-stop cause
		s.att.UnlockTx(tx.txid)
		s.frames.ExclusiveRelease(f)
	}()
	if h := s.logFault.Load(); h != nil {
		(*h)(typ) // test seam (D653); nil in production
	}
	lsn, err := tx.logRecord(&tx.credits, typ)
	logged = true
	noRoom := errors.Is(err, wal.ErrNoRoom)
	switch {
	case err == nil:
		s.att.ClearLocked(tx.txid)
	case noRoom:
		// The disk has no space for a very large COMMIT record. Nothing was
		// appended, so the change is taken back as above, and the transaction is
		// as it was: the caller rolls it back.
		atomic.StoreUint64(&words[base+2], oldTS)
		atomic.StoreUint64(&words[base+4], oldState)
	}
	s.att.UnlockTx(tx.txid)
	s.frames.ExclusiveRelease(f)
	if noRoom {
		return 0, pagefile.WrapDiskFull(err)
	}
	if err != nil {
		return 0, s.fail(fmt.Errorf("log TXHDR state %d of %#x: %w", state, tx.txid, err))
	}
	tx.noteEnd(state, commitTS, flags)
	s.ended.set(int(tx.stream)) // before the end is published: a pass that sees it finds the mark
	return lsn, nil
}

// checkActiveTxHdr verifies, under the exclusive latch of frame f, that the
// record at off of the TXHDR page is this transaction's ACTIVE TXHDR.
func (tx *Tx) checkActiveTxHdr(f uint32, off int) error {
	s := tx.s
	var hdr [8]uint64
	s.arena.CopyWords(f, 0, hdr[:])
	pi := DecodePageInfo(&hdr)
	if err := pi.Validate(tx.txHdr.Page()); err != nil {
		return err
	}
	if pi.Stream != uint32(tx.stream) || off+TxHdrBytes > int(pi.Header.Lower) {
		return corruptPtr(tx.txHdr, "TXHDR pointer outside its stream's appended bytes")
	}
	var w [TxHdrBytes / 8]uint64
	s.arena.CopyWords(f, off/8, w[:])
	if w[0] != frameWord(KindTxHdr, 0, TxHdrBytes) || w[1] != tx.txid || w[2] != 0 ||
		w[4] != uint64(TxActive) || w[5] != TxHdrBytes {
		return corruptPtr(tx.txHdr, "TXHDR is not the transaction's active header")
	}
	return nil
}

// Release ends the transaction's hold on its undo stream, after its commit was
// published or its rollback ended; the caller then gives the stream up in the
// commit-status table (mvcc.CommitStatus.Release / Abort), so the next owner
// finds it free here. A prepared record is cancelled and the tail pin dropped.
// The Tx must not be used afterwards, and its owner drops every reference to it: it goes to
// a pool, and a second Release after the next [Store.Begin] would end the transaction that
// has it then. It has one owner at a time, the write transaction (graph/lpg/paged) or the
// [RollbackPool].
func (tx *Tx) Release() {
	s := tx.s
	if s == nil {
		return
	}
	if tx.pend.applied {
		// An applied record that the caller never finished: its WAL record
		// is unknown, so the store fail-stops.
		_ = tx.finish(fmt.Errorf("undo record of %#x released unfinished", tx.txid)) // the store's fail-stop error is reported by every later call
	}
	tx.Cancel()
	tx.unpin()
	tx.dropCredits()
	tx.st.owner.CompareAndSwap(tx.txid, 0)
	if tx.committed {
		s.txEnded()
	}
	clear(tx.changes)
	tx.changes = tx.changes[:0]
	tx.prec = pagecache.PageRecord{}
	tx.s, tx.st = nil, nil
	tx.txid, tx.txHdr, tx.last, tx.undoNxt, tx.bytes, tx.reserved = 0, 0, 0, 0, 0, 0
	tx.stream, tx.purgeWork, tx.committed, tx.pastLimit, tx.hdrDue = 0, false, false, false, false
	s.txPool.Put(tx)
}

// logRecord logs tx.changes with main data tx.main as one record of type typ,
// drawing WAL buffer space from c.
func (tx *Tx) logRecord(c *wal.Credits, typ wal.RecordType) (int64, error) {
	tx.prec = pagecache.PageRecord{Main: tx.main, Changes: tx.changes, TxID: tx.txid, Type: typ}
	lsn, err := tx.s.logger.LogWith(c, &tx.log, &tx.prec)
	clear(tx.changes)
	return lsn, err
}

// maxRetainedMain bounds the record buffer a pooled Tx keeps.
const maxRetainedMain = 256 << 10

// ownRecordCredits is the WAL space the Tx takes before latching for one of
// its own records (TX_BEGIN, UNDO_PAGE_INIT, COMMIT): a frame of at most
// wal.MaxWriteRecordBytes — UNDO_PAGE_INIT carries at most three page images
// plus an INIT — and its frame header.
const ownRecordCredits = wal.MaxWriteRecordBytes + wal.PagedHeaderSize

// takeCredits fills tx.credits for one own record, holding no latch
// (format §15.1, 3390 C8). extra is added for a record larger than
// ownRecordCredits (a COMMIT with many count deltas); wal.ErrCreditsTooLarge
// refuses more than half of the WAL buffer.
func (tx *Tx) takeCredits(ctx context.Context, extra int64) error {
	need := ownRecordCredits + extra - tx.credits.Bytes()
	if need <= 0 {
		return nil
	}
	return tx.s.wal.AcquireCredits(ctx, &tx.credits, need)
}

// dropCredits returns the credits left after an own record.
func (tx *Tx) dropCredits() { tx.s.wal.ReleaseCredits(&tx.credits) }

// applyAppend stores the record rec at off of the undo page in frame f (held
// exclusively) and advances its lower and itemCount — exactly what the APPEND
// op redoes — and, when first, sets firstTxHdrOff to off. Every word is stored
// atomically, because optimistic readers may be copying the frame (§1.3).
func (s *Store) applyAppend(f uint32, off uint16, rec []byte, first bool) {
	words := s.arena.Words(f)
	base := int(off) / 8
	for i := range len(rec) / 8 {
		atomic.StoreUint64(&words[base+i], binary.LittleEndian.Uint64(rec[8*i:]))
	}
	w3 := atomic.LoadUint64(&words[3])
	items := (w3 >> 32) & 0xFFFF
	lower := uint64(int(off) + len(rec)) //nolint:gosec // G115: within the page.
	atomic.StoreUint64(&words[3], lower|uint64(pagefile.PageSize)<<16|(items+1)<<32)
	if first {
		w7 := atomic.LoadUint64(&words[7])
		atomic.StoreUint64(&words[7], w7&^(uint64(0xFFFF)<<32)|uint64(off)<<32)
	}
}

// latchSet is the set of frames an UNDO_PAGE_INIT holds exclusively, released
// in reverse acquisition order.
type latchSet struct {
	s      *Store
	frames [4]uint32
	n      int
}

func (l *latchSet) add(f uint32) { l.frames[l.n] = f; l.n++ }

func (l *latchSet) releaseAll() {
	for l.n > 0 {
		l.n--
		l.s.frames.ExclusiveRelease(l.frames[l.n])
	}
}

// loadWords returns words [first, first+4) of frame f with atomic loads.
func (s *Store) loadWords(f uint32, first int) [4]uint64 {
	var w [4]uint64
	s.arena.CopyWords(f, first, w[:])
	return w
}

// linkPage is the apply function of the allocation of a new tail page al: in
// one UNDO_PAGE_INIT record (format §14.5) it initialises the new page,
// links it after the old tail (nextPage), points the stream's directory entry
// at it, and marks it ALLOCATED in the space map.
//
// Latch sequence: the new page first, through pagecache.Pager.NewPage — it is
// unreachable by any other goroutine until this record publishes it, so it
// cannot take part in a latch cycle, and the wait for its frame happens before
// any other latch is held; then the old tail (own undo page); then the
// directory and space-map pages in ascending page id (format §15.1). The
// shared pages are faulted before any latch is taken.
func (tx *Tx) linkPage(ctx context.Context, al pagefile.Allocation) error {
	s, st := tx.s, tx.st
	dirPage, dirOff := DirLocation(int(tx.stream))
	if al.Kind != pagefile.FileKindUndo || al.Page == dirPage || al.MapPage == dirPage {
		return s.fail(corruptPage(al.Page, "allocator returned an unusable undo page"))
	}
	hasTail := st.tailPage != 0
	if _, err := s.pager.Fault(ctx, pagefile.FileKindUndo, dirPage); err != nil {
		return err
	}
	if _, err := s.pager.Fault(ctx, pagefile.FileKindUndo, al.MapPage); err != nil {
		return err
	}
	if hasTail {
		if _, err := s.pager.Fault(ctx, pagefile.FileKindUndo, st.tailPage); err != nil {
			return err
		}
	}

	if err := tx.takeCredits(ctx, 0); err != nil {
		return err
	}
	defer tx.dropCredits()
	ls := latchSet{s: s}
	defer ls.releaseAll()
	nf, err := s.pager.NewPage(ctx, pagefile.FileKindUndo, al.Page)
	if err != nil {
		return err
	}
	ls.add(nf)
	var tf uint32
	if hasTail {
		if tf, err = s.latchX(ctx, st.tailPage); err != nil {
			return err
		}
		ls.add(tf)
		if err := tx.checkTail(tf); err != nil {
			return s.fail(err)
		}
	}
	lo, hi := dirPage, al.MapPage
	if hi < lo {
		lo, hi = hi, lo
	}
	f1, err := s.latchX(ctx, lo)
	if err != nil {
		return err
	}
	ls.add(f1)
	f2, err := s.latchX(ctx, hi)
	if err != nil {
		return err
	}
	ls.add(f2)
	df, mf := f1, f2
	if lo != dirPage {
		df, mf = f2, f1
	}

	// Validate the shared pages under their latches.
	dirHdr := s.loadWords(df, 0)
	if h := pagefile.HeaderFromWords(dirHdr); h.Type != pagefile.PageTypeUndoDirectory || h.Owner != dirPage-DirFirstPage {
		return s.fail(corruptPage(dirPage, "undo directory page has a wrong type or owner"))
	}
	entryWords := s.loadWords(df, dirOff/8)
	e, err := DecodeDirEntry(entryWords, dirPage)
	if err == nil && e.TailPage != st.tailPage {
		err = corruptPage(dirPage, "directory tail disagrees with the stream state")
	}
	if err != nil {
		return s.fail(err)
	}
	mapHdr := s.loadWords(mf, 0)
	if h := pagefile.HeaderFromWords(mapHdr); h.Type != pagefile.PageTypeSpaceMap || h.Owner != al.Group {
		return s.fail(corruptPage(al.MapPage, "space-map page has a wrong type or owner"))
	}
	mword, shift, ok := pagefile.SpaceMapField(al.PageInGroup)
	if !ok {
		return s.fail(corruptPage(al.MapPage, "space-map field out of range"))
	}
	mapWords := s.arena.Words(mf)
	cur := atomic.LoadUint64(&mapWords[mword])
	if pagefile.SpaceCodeAt(cur, shift) != pagefile.SpaceFree {
		return s.fail(corruptPage(al.MapPage, "allocated undo page is not FREE in the space map"))
	}

	// New values.
	seq, prev := uint64(1), uint64(0)
	if hasTail {
		seq, prev = st.tailSeq+1, st.tailPage
	}
	head, headSeq := e.Head, e.HeadPageSeq
	if !hasTail {
		head, headSeq = MakePtr(al.Page, PageHeaderBytes), seq
	}
	nw := pageWords(uint32(tx.stream), seq, prev)

	// Op streams, one per block, in the §14.5 block order.
	var hb [32]byte
	for i := range 4 {
		binary.LittleEndian.PutUint64(hb[8*i:], nw[4+i])
	}
	opsNew, opsTail, opsDir, opsMap := &tx.ops[0], &tx.ops[1], &tx.ops[2], &tx.ops[3]
	s.logger.ResetOps(opsNew)
	opsNew.Init(uint8(pagefile.PageTypeUndo), uint64(tx.stream), hb[:])
	opsNew.Hdr(PageHeaderBytes, pagefile.PageSize, 0)
	s.logger.ResetOps(opsTail)
	if hasTail {
		var nb [8]byte
		binary.LittleEndian.PutUint64(nb[:], al.Page)
		opsTail.Put(offNextPage, nb[:])
	}
	s.logger.ResetOps(opsDir)
	// The first page of a stream also sets the entry's free-from page (word
	// 3, D614): nothing before it is left to free. A later page leaves it to
	// purge.
	var eb [DirEntryBytes]byte
	binary.LittleEndian.PutUint64(eb[0:], uint64(head))
	binary.LittleEndian.PutUint64(eb[8:], al.Page)
	binary.LittleEndian.PutUint64(eb[16:], headSeq)
	entry := eb[:24]
	if !hasTail {
		binary.LittleEndian.PutUint64(eb[24:], al.Page)
		entry = eb[:]
	}
	opsDir.Put(uint16(dirOff), entry) //nolint:gosec // G115: dirOff < PageSize.
	s.logger.ResetOps(opsMap)
	opsMap.MapSet(al.PageInGroup, uint8(pagefile.SpaceAllocated))
	tx.changes = tx.changes[:0]
	for i, o := range [4]*wal.OpBuffer{opsNew, opsTail, opsDir, opsMap} {
		if i == 1 && !hasTail {
			continue
		}
		ob, err := o.Bytes()
		if err != nil {
			return err
		}
		frame := [4]uint32{nf, tf, df, mf}[i]
		tx.changes = append(tx.changes, pagecache.PageChange{Ops: ob, Frame: frame, WillInit: i == 0})
	}
	tx.main = wal.AppendUndoPageInitMain(tx.main[:0], tx.stream)

	// Apply and log.
	for i := range tx.changes {
		s.logger.BeginChange(tx.changes[i].Frame)
	}
	newWords := s.arena.Words(nf)
	for i := 1; i < len(nw); i++ {
		atomic.StoreUint64(&newWords[i], nw[i])
	}
	if hasTail {
		atomic.StoreUint64(&s.arena.Words(tf)[offNextPage/8], al.Page)
	}
	dirWords := s.arena.Words(df)
	atomic.StoreUint64(&dirWords[dirOff/8], uint64(head))
	atomic.StoreUint64(&dirWords[dirOff/8+1], al.Page)
	atomic.StoreUint64(&dirWords[dirOff/8+2], headSeq)
	if !hasTail {
		atomic.StoreUint64(&dirWords[dirOff/8+3], al.Page)
	}
	atomic.StoreUint64(&mapWords[mword], pagefile.WithSpaceCode(cur, shift, pagefile.SpaceAllocated))
	_, err = tx.logRecord(&tx.credits, wal.RecUndoPageInit)
	if err != nil {
		return s.fail(fmt.Errorf("log UNDO_PAGE_INIT of stream %d: %w", tx.stream, err))
	}
	tx.unpin()
	st.tailPage, st.tailSeq, st.lower, st.hasTxHdr = al.Page, seq, PageHeaderBytes, false
	s.pagesInit.Add(1)
	s.livePages.Add(1)
	s.pageLinked()
	return nil
}

// loadStream loads the state of stream si from its directory entry and tail
// page, and finds its newest TXHDR by walking back from the tail to the first
// page holding a TXHDR (bounded by the pages between the stream's head and
// tail). It runs once per stream per process, when a transaction first
// acquires the stream; the caller holds no latch.
func (s *Store) loadStream(ctx context.Context, st *stream, si int) error {
	img, ok := s.pagePool.Get().(*[pagefile.PageSize / 8]uint64)
	if !ok {
		img = new([pagefile.PageSize / 8]uint64)
	}
	defer s.pagePool.Put(img)

	dirPage, dirOff := DirLocation(si)
	if err := s.pager.ReadPage(ctx, pagefile.FileKindUndo, dirPage, img); err != nil {
		return err
	}
	hw := [4]uint64{img[0], img[1], img[2], img[3]}
	ew := [4]uint64{img[dirOff/8], img[dirOff/8+1], img[dirOff/8+2], img[dirOff/8+3]}
	if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeUndoDirectory || h.Owner != dirPage-DirFirstPage {
		return s.fail(corruptPage(dirPage, "undo directory page has a wrong type or owner"))
	}
	e, err := DecodeDirEntry(ew, dirPage)
	if err != nil {
		return s.fail(err)
	}
	if e.TailPage == 0 {
		st.tailPage, st.tailSeq, st.lower, st.hasTxHdr, st.lastTxHdr = 0, 0, 0, false, 0
		st.loaded = true
		return nil
	}
	if err := s.checkPage(e.TailPage); err != nil {
		return s.fail(err)
	}
	if err := s.checkPtr(e.Head); err != nil {
		return s.fail(err)
	}
	if err := s.pager.ReadPage(ctx, pagefile.FileKindUndo, e.TailPage, img); err != nil {
		return err
	}
	pi, err := pageOf(img, e.TailPage, si)
	if err != nil {
		return s.fail(err)
	}
	if pi.Next != 0 || pi.Seq < e.HeadPageSeq {
		return s.fail(corruptPage(e.TailPage, "directory tail page is not the stream's tail"))
	}
	st.tailPage, st.tailSeq, st.lower, st.hasTxHdr = e.TailPage, pi.Seq, pi.Header.Lower, pi.FirstTxHdrOff != 0

	page := e.TailPage
	for steps := uint64(0); ; steps++ {
		if steps > s.alloc.Extent() {
			return s.fail(corruptPage(page, "undo page chain does not terminate"))
		}
		if pi.FirstTxHdrOff != 0 {
			last, err := lastTxHdrIn(img, page, &pi)
			if err != nil {
				return s.fail(err)
			}
			st.lastTxHdr = last
			break
		}
		// The walk stops at the head's page, and at the free-from page: purge
		// frees the pages before it, the head's page included when an advance
		// is deferred (purge.go, D646). The previous TXHDR is then unknown;
		// the history-list link is never followed past the head.
		if pi.Seq <= e.HeadPageSeq || pi.Prev == 0 || page == e.FreeFrom {
			st.lastTxHdr = 0
			break
		}
		if f := s.loadStep.Load(); f != nil {
			(*f)(si)
		}
		prev := pi.Prev
		pp, err := s.pageBefore(ctx, img, page, &pi, si)
		if errors.Is(err, ErrCorrupt) {
			// Purge goes on beside this walk. It may have freed the page since the directory
			// entry was read, and another stream may have it now (rmp #4127).
			purged, perr := s.purgedBelow(ctx, si, pi.Seq)
			if perr != nil {
				return perr
			}
			if purged {
				st.lastTxHdr = 0
				break
			}
			return s.fail(err)
		}
		if err != nil {
			return err
		}
		page, pi = prev, pp
	}
	st.loaded = true
	return nil
}

// pageBefore reads into img the page before page, whose header is pi, in the chain of stream si.
func (s *Store) pageBefore(ctx context.Context, img *[pagefile.PageSize / 8]uint64, page uint64, pi *PageInfo, si int) (PageInfo, error) {
	prev := pi.Prev
	if err := s.checkPage(prev); err != nil {
		return PageInfo{}, err
	}
	if err := s.pager.ReadPage(ctx, pagefile.FileKindUndo, prev, img); err != nil {
		return PageInfo{}, err
	}
	pp, err := pageOf(img, prev, si)
	if err == nil && (pp.Next != page || pp.Seq+1 != pi.Seq) {
		err = corruptPage(prev, "undo page chain is inconsistent")
	}
	return pp, err
}

// purgedBelow reports whether purge may have freed the pages of stream si with a sequence below seq:
// the head, or the free-from page of a deferred advance, has passed them.
func (s *Store) purgedBelow(ctx context.Context, si int, seq uint64) (bool, error) {
	var hdr [8]uint64
	for {
		e, err := s.readDirEntry(ctx, si, &hdr)
		if err != nil {
			return false, err
		}
		if e.HeadPageSeq >= seq {
			return true, nil
		}
		if e.FreeFrom == 0 {
			return false, nil
		}
		var w [8]uint64
		if err := s.copyWords(ctx, e.FreeFrom, 0, w[:], &hdr); err != nil {
			return false, err
		}
		if pi, err := pageInfo(&w, e.FreeFrom); err == nil && int(pi.Stream) == si {
			return pi.Seq >= seq, nil
		}
		// The free-from page is not one of the stream: purge has gone on since, or it is damaged.
		again, err := s.readDirEntry(ctx, si, &hdr)
		if err != nil || again == e {
			return false, err
		}
	}
}

// pageOf decodes and validates the undo page image img of page, which must
// belong to stream si.
func pageOf(img *[pagefile.PageSize / 8]uint64, page uint64, si int) (PageInfo, error) {
	hdr := [8]uint64(img[:8])
	pi, err := pageInfo(&hdr, page)
	if err != nil {
		return PageInfo{}, err
	}
	if int(pi.Stream) != si {
		return PageInfo{}, corruptPage(page, "undo page belongs to another stream")
	}
	return pi, nil
}

// lastTxHdrIn returns the newest TXHDR of the undo page image img, walking its
// records forward from firstTxHdrOff. Every record frame is checked.
func lastTxHdrIn(img *[pagefile.PageSize / 8]uint64, page uint64, pi *PageInfo) (Ptr, error) {
	off, lower := int(pi.FirstTxHdrOff), int(pi.Header.Lower)
	if Kind(img[off/8]) != KindTxHdr { //nolint:gosec // G115: kind byte extraction by design.
		return 0, corruptPage(page, "first TXHDR offset does not name a TXHDR")
	}
	last := off
	for i := 0; off < lower; i++ {
		if i >= maxRecordsPerPage {
			return 0, corruptPage(page, "undo page holds more records than fit")
		}
		w := img[off/8]
		n := int(w >> 32)
		if (w>>16)&0xFFFF != 0 || n < FrameBytes || n%8 != 0 || n > lower-off || img[(off+n)/8-1] != uint64(n) {
			return 0, corruptPage(page, "undo record frame out of range")
		}
		if Kind(w) == KindTxHdr { //nolint:gosec // G115: kind byte extraction by design.
			last = off
		}
		off += n
	}
	return MakePtr(page, uint16(last)), nil //nolint:gosec // G115: last < PageSize.
}
