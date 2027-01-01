package undo

import (
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Rollback (format §13.3, §14.5 CLR/END, §15.5, §15.7 step 7, §15.8; sprint
// 382 task 3427; 3390 C5, C14; 3394 DECISION 4303).
//
// A runtime abort and the undo of a recovery loser share one path: from the
// transaction's undoNxtPtr (when a CLR exists) or its newest undo record, walk
// the stream backward to its TXHDR; each record's target is restored by the
// [Restorer] — node, relationship, dense entry, schema record, user key,
// index entry or bit, overflow chain page — as one CLR whose undoNxtPtr is the
// record's predecessor; at the TXHDR one END record sets it ROLLED_BACK and
// removes the active-transaction entry, so recovery never undoes the
// transaction again. Then the undo stream is released and the commit-status
// entry becomes ABORTED(freeTS) — writers waiting on the txid are released —
// and purge is told: it frees the undo and returns the ids of rolled-back
// inserts to their free sets (format §15.6).
//
// Each step copies its undo record out ([Store.Read]) and holds no undo latch
// while the restore latches data pages (3390 C5). The step's WAL credits are
// taken holding no latch and no lock ([CreditTaker]) and returned after the
// step, so nothing is held between steps. Rollback allocates no data
// page. It writes undo only for index entries that purge must check again and
// that the transaction left no record of (rmp #3972): those appends may link an
// undo page, no undo limit refuses them, and on a full disk rollback goes on
// without them.
//
// Cancellation (3390 C14): a runtime rollback runs synchronously on the
// caller's context; when that context ends, or a step fails with an error that
// does not stop the store, the rest is handed to the bounded rollback pool and
// the caller receives the error. The pool's queue holds at most one job per
// undo stream — each pending rollback owns its stream — so it never overflows.
// Close stops the pool between steps: every step is one CLR, so the boundary
// is a CLR boundary; the transaction stays in the active-transaction table as
// ABORTING with its undoNxtPtr, the final checkpoint captures it, and the next
// Open rolls it back as a loser.

// Rollback pool bounds and defaults.
const (
	// DefaultRollbackWorkers is the default number of background rollback
	// goroutines.
	DefaultRollbackWorkers = 2
	// MaxRollbackWorkers bounds the background rollback goroutines (the
	// user's worker cap of 8 until measured otherwise, 3390 C13).
	MaxRollbackWorkers = 8
	// maxStepAttempts bounds the consecutive failed attempts of one
	// background rollback step before the store fail-stops.
	maxStepAttempts = 32
	// minRetryWait and maxRetryWait bound the back-off between attempts.
	minRetryWait = time.Millisecond
	maxRetryWait = time.Second
)

// Errors of rollback.
var (
	// ErrRollbackConfig reports a [RollbackConfig] the pool cannot run with.
	ErrRollbackConfig = errors.New("undo: invalid rollback configuration")
	// ErrRollbackClosed reports a rollback handed to a closed pool: the
	// transaction stays ABORTING in the active-transaction table and the
	// next Open rolls it back.
	ErrRollbackClosed = fmt.Errorf("undo: rollback pool closed: %w", pagefile.ErrStoreClosed)
)

// Restorer applies the data side of one rollback step (format §15.5): for an
// UPDATE record it restores prevHeader and the before-image of its target (or
// clears a created record, freeing a new run), for IDXINS it deletes the
// index entry, for IDXBIT it clears the bit, for CHAINALLOC it frees the chain
// page. It logs exactly one CLR through lg — [CLRLogger.LogLeaf] for a B+tree
// leaf, [CLRLogger.LogChanges] for several pages — or none when the step
// changes nothing (an index entry already absent, a bit already clear). It
// takes the step's WAL credits with [CLRLogger.TakeCredits] before its first
// page latch and after any lock of its own. rec's Key and Image alias the
// rollback's buffer and are valid only during the call.
//
// It returns ctx's error and transient page-cache errors with nothing
// changed; an error after a page changed and before the CLR is logged is
// fail-stop for its store. An error after the CLR is logged is that of the leaf
// merge that follows a delete: the step is complete and is not repeated.
// store/record.RollbackRouter implements it. Implementations are safe for
// concurrent use by any number of goroutines (rollbacks of distinct
// transactions run concurrently).
type Restorer interface {
	Restore(ctx context.Context, rec *Record, lg *CLRLogger) error
}

// RollbackConfig configures [NewRollbackPool]. The pool uses, but does not
// own, every component it names.
//
// A RollbackConfig is a plain value; NewRollbackPool does not retain it.
type RollbackConfig struct {
	// Store is the undo store whose transactions are rolled back.
	Store *Store
	// Status is the commit-status table: ACTIVE → ABORTING at the start of
	// a runtime rollback, ABORTED(freeTS) at its end.
	Status *mvcc.CommitStatus
	// Clock supplies freeTS, the visible frontier read after END.
	Clock *mvcc.Clock
	// Restorer applies the data side of each step.
	Restorer Restorer
	// Workers is the number of background rollback goroutines; 0 selects
	// DefaultRollbackWorkers; at most MaxRollbackWorkers.
	Workers int
	// Label names the store in its goroutines' pprof labels ("store"), so
	// the goroutines of two stores in one process are told apart; empty
	// selects "paged".
	Label string
}

// RollbackStats is a point-in-time view of the rollback pool. It is a plain
// value.
type RollbackStats struct {
	// Workers is the number of background goroutines alive; Queued the
	// rollbacks waiting for one.
	Workers, Queued int
	// Completed counts rollbacks that ended, with END unless the transaction had
	// logged nothing; HandedOff runtime
	// rollbacks handed to the pool; Losers recovery losers queued;
	// Abandoned rollbacks left to the next Open by Close; Failed rollbacks
	// that fail-stopped the store.
	Completed, HandedOff, Losers, Abandoned, Failed uint64
	// Steps counts undo records undone; CLRs the CLR records logged;
	// Retries background step attempts retried.
	Steps, CLRs, Retries uint64
}

// rollbackJob is one transaction to roll back from next.
type rollbackJob struct {
	tx    *Tx
	next  Ptr
	ended bool // END is logged and the Tx released
}

// rollbackBuffers is the per-rollback working memory: the record copy, the
// backward walk's scratch and the CLR logger (about 64 KiB, pooled).
type rollbackBuffers struct {
	lg   CLRLogger
	rec  ReadBuffer
	walk ReadBuffer
}

// RollbackPool rolls transactions back: synchronously for a runtime abort
// ([RollbackPool.Rollback]) and with a bounded pool of background goroutines
// for the rest of a cancelled rollback and for recovery losers
// ([RollbackPool.RecoverLoser]).
//
// RollbackPool is safe for concurrent use by any number of goroutines:
// Rollback, RecoverLoser, Stats and Err may be called concurrently; Start and
// Close are serialised by an internal mutex.
type RollbackPool struct {
	label    string // pprof "store" label
	s        *Store
	status   *mvcc.CommitStatus
	clock    *mvcc.Clock
	restorer Restorer
	queue    chan rollbackJob
	bufs     sync.Pool // *rollbackBuffers
	workers  int

	lifeMu  sync.RWMutex // closed, started, cancel; RLock around queue sends
	closed  bool
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	failed atomic.Pointer[error]

	alive                                                atomic.Int64
	completed, handedOff, losers, abandoned, failedCount atomic.Uint64
	steps, clrs, retries                                 atomic.Uint64
	// retrying is the error of the last step that a rollback waits to repeat.
	retrying atomic.Pointer[error]
}

// NewRollbackPool returns the rollback pool of cfg.Store. It validates the
// configuration (wrapping [ErrRollbackConfig]); it starts no goroutine
// ([RollbackPool.Start] does). Its queue holds one job per undo stream.
func NewRollbackPool(cfg *RollbackConfig) (*RollbackPool, error) {
	if cfg == nil || cfg.Store == nil || cfg.Status == nil || cfg.Clock == nil || cfg.Restorer == nil {
		return nil, fmt.Errorf("%w: rollback needs the undo store, commit-status table, clock and restorer", ErrRollbackConfig)
	}
	w := cfg.Workers
	if w == 0 {
		w = DefaultRollbackWorkers
	}
	if w < 1 || w > MaxRollbackWorkers {
		return nil, fmt.Errorf("%w: %d workers outside [1, %d]", ErrRollbackConfig, cfg.Workers, MaxRollbackWorkers)
	}
	p := &RollbackPool{
		s: cfg.Store, status: cfg.Status, clock: cfg.Clock, restorer: cfg.Restorer, label: storeLabel(cfg.Label),
		queue: make(chan rollbackJob, cfg.Store.Streams()), workers: w,
	}
	p.bufs.New = func() any { return new(rollbackBuffers) }
	return p, nil
}

// Start launches the background goroutines (labelled gograph=undo-rollback
// and store=<Label>), which run queued rollbacks until [RollbackPool.Close] or
// ctx's cancellation. Open calls it after recovery has queued its losers
// ([RollbackPool.RecoverLoser]) and [Purger.Start] has returned. It returns [ErrRollbackClosed] after Close and
// does nothing when already started.
func (p *RollbackPool) Start(ctx context.Context) error {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	if p.closed {
		return ErrRollbackClosed
	}
	if p.started {
		return nil
	}
	lctx, cancel := context.WithCancel(ctx)
	p.started, p.cancel = true, cancel
	for range p.workers {
		p.wg.Add(1)
		p.alive.Add(1)
		go pprof.Do(lctx, pprof.Labels("gograph", "undo-rollback", "store", p.label), func(ctx context.Context) {
			defer func() {
				p.alive.Add(-1)
				p.wg.Done()
			}()
			p.work(ctx)
		})
	}
	return nil
}

// Close stops the background goroutines between steps and waits for them
// (format §15.8: the rollback pool stops before the final checkpoint). Every
// rollback not finished — running or queued — is abandoned at a CLR boundary:
// its Tx is released and it stays ABORTING in the active-transaction table,
// so the final checkpoint records it and the next Open rolls it back. Close is
// idempotent.
func (p *RollbackPool) Close() {
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return
	}
	p.closed = true
	cancel := p.cancel
	p.lifeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
	for {
		select {
		case j := <-p.queue:
			p.abandon(&j)
		default:
			return
		}
	}
}

// Err returns nil while every rollback has completed or is progressing, and
// the first fail-stop error a rollback met otherwise.
func (p *RollbackPool) Err() error {
	if e := p.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// Stats returns a point-in-time view of the pool. It takes no lock.
func (p *RollbackPool) Stats() RollbackStats {
	return RollbackStats{
		Workers: int(p.alive.Load()), Queued: len(p.queue),
		Completed: p.completed.Load(), HandedOff: p.handedOff.Load(), Losers: p.losers.Load(),
		Abandoned: p.abandoned.Load(), Failed: p.failedCount.Load(),
		Steps: p.steps.Load(), CLRs: p.clrs.Load(), Retries: p.retries.Load(),
	}
}

// Rollback rolls the transaction of tx back: its commit-status entry becomes
// ABORTING (conflicting writers keep waiting on it, readers see none of its
// writes), its active-transaction entry ABORTING, every undo record from its
// newest to its TXHDR is undone as one CLR, END closes it (a transaction that logged
// nothing needs neither), tx is released and
// the entry becomes ABORTED, releasing the waiters. The caller holds no latch
// and must not use tx after Rollback returns, whatever it returns, except
// when the error wraps [ErrTxState] (tx was not rolled back and is still the
// caller's).
//
// When ctx ends or a step fails with an error that does not stop the store,
// the rest of the rollback is handed to the background pool and Rollback
// returns that error (3390 C14): the transaction stays ABORTING until the pool
// finishes it. A corruption or a store failure fail-stops the undo store and is
// returned. It fails with [ErrTxState] for a nil, released or committed tx,
// one with an applied unlogged record, or one whose commit-status entry is not
// ACTIVE or ABORTING.
func (p *RollbackPool) Rollback(ctx context.Context, tx *Tx) error {
	if tx == nil || tx.s != p.s || tx.committed || tx.pend.applied {
		return fmt.Errorf("%w: rollback of a released, committed or mid-record transaction", ErrTxState)
	}
	if err := p.markAborting(tx.txid); err != nil {
		return err
	}
	tx.Cancel()
	j := rollbackJob{tx: tx, next: tx.last}
	defer func() {
		if j.tx == nil || j.ended {
			return // the job was released, ended or handed over: nothing to settle
		}
		// A panic while the rollback runs on the caller's goroutine, or the end
		// of that goroutine by runtime.Goexit, which recover does not report (a
		// step calls the store's metrics backend): the job, whose
		// next pointer names the first record not yet undone, is handed
		// to the background pool, as on a step's error, so the
		// transaction still ends ABORTED and its stream is released
		// (sprint 382 D653). The panic propagates.
		r := recover()
		if p.enqueue(j) == nil {
			p.handedOff.Add(1)
		}
		if r != nil {
			panic(r)
		}
	}()
	if err := p.s.Err(); err != nil {
		p.failJob(&j, err)
		return err
	}
	if tx.hdrDue {
		return p.endUnbegun(&j)
	}
	if err := p.setAborting(tx, 0); err != nil {
		p.failJob(&j, err)
		return err
	}
	b, _ := p.bufs.Get().(*rollbackBuffers)
	err := p.walk(ctx, &j, b)
	p.bufs.Put(b)
	switch {
	case err == nil:
		return nil
	case j.ended || p.fatal(err):
		p.failJob(&j, err)
		return err
	}
	herr := p.enqueue(j)
	j.tx = nil // enqueue owns the job now: queued, abandoned or failed
	if herr != nil {
		return errors.Join(err, herr)
	}
	p.handedOff.Add(1)
	metrics.IncCounter("undo.rollback.handoffs", 1)
	return err
}

// RecoverLoser queues the rollback of a recovery loser (format §15.7 step 7):
// e is its surviving active-transaction entry, which recovery has re-registered
// in the table as ABORTING, and whose txid recovery has entered in the
// commit-status table as ABORTING (mvcc.CommitStatus.RegisterLoser). The
// rollback starts from e.UndoNxtPtr when a CLR exists, else e.LastUndoPtr, and
// runs on the background pool once [RollbackPool.Start] has run. The loser's
// undo stream is held in the undo store until its rollback ends.
//
// It fails with [ErrInvalidTxID] or a *[CorruptError] for an entry that does
// not name a transaction of a served stream with well-formed pointers,
// [ErrStreamHeld] when the stream is held, and [ErrRollbackClosed] after
// Close.
func (p *RollbackPool) RecoverLoser(e wal.ATTEntry) error {
	s := p.s
	if err := s.Err(); err != nil {
		return err
	}
	if e.TxID < mvcc.TxIDBase || e.TxID == mvcc.AbortedTS {
		return fmt.Errorf("%w: loser %#x is not a transaction id", ErrInvalidTxID, e.TxID)
	}
	si := mvcc.TxIDStream(e.TxID)
	if si >= len(s.streams) {
		return fmt.Errorf("%w: loser %#x names stream %d of %d", ErrInvalidTxID, e.TxID, si, len(s.streams))
	}
	if e.State != wal.ATTActive && e.State != wal.ATTAborting {
		return fmt.Errorf("%w: loser %#x in active-transaction state %d", ErrInvalidTxID, e.TxID, e.State)
	}
	hdr, last, nxt := Ptr(e.TxHdrPtr), Ptr(e.LastUndoPtr), Ptr(e.UndoNxtPtr)
	if hdr.IsNull() || last.IsNull() {
		return s.fail(corruptPtr(hdr, "loser entry without its TXHDR or newest undo record"))
	}
	for _, ptr := range [...]Ptr{hdr, last, nxt} {
		if ptr.IsNull() {
			continue
		}
		if err := s.checkPtr(ptr); err != nil {
			return s.fail(err)
		}
	}
	st := &s.streams[si]
	if !st.owner.CompareAndSwap(0, e.TxID) {
		return fmt.Errorf("%w: stream %d of loser %#x", ErrStreamHeld, si, e.TxID)
	}
	tx, ok := s.txPool.Get().(*Tx)
	if !ok {
		tx = new(Tx)
	}
	tx.s, tx.st, tx.txid, tx.stream = s, st, e.TxID, uint16(si) //nolint:gosec // G115: si < len(streams) <= MaxStreams.
	tx.txHdr, tx.last = hdr, last
	j := rollbackJob{tx: tx, next: last}
	if !nxt.IsNull() {
		j.next = nxt
	}
	if err := p.enqueue(j); err != nil {
		return err // tx is released, and may be another transaction's by now
	}
	p.losers.Add(1)
	return nil
}

// markAborting moves txid from ACTIVE to ABORTING in the commit-status table;
// an entry already ABORTING is accepted.
func (p *RollbackPool) markAborting(txid uint64) error {
	err := p.status.MarkAborting(txid)
	if err == nil {
		return nil
	}
	if st, _ := p.status.Resolve(txid); st == mvcc.StatusAborting {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrTxState, err)
}

// setAborting records tx's active-transaction entry as ABORTING with undoNxt
// (0 before the first CLR). The section under the shard latch does no I/O
// and no page latch is held.
func (p *RollbackPool) setAborting(tx *Tx, undoNxt Ptr) error {
	err := p.s.underATT(tx.txid, func() error {
		return p.s.att.SetLocked(wal.ATTEntry{
			TxID: tx.txid, TxHdrPtr: uint64(tx.txHdr), LastUndoPtr: uint64(tx.last),
			UndoNxtPtr: uint64(undoNxt), State: wal.ATTAborting,
		})
	})
	if err != nil {
		return p.s.fail(fmt.Errorf("mark %#x ABORTING in the active-transaction table: %w", tx.txid, err))
	}
	return nil
}

// enqueue hands j to the background pool, which owns its Tx from then on, whatever
// enqueue returns: on an error it is released already. The queue holds one job per
// stream and every job owns its stream, so a full queue is an internal
// invariant violation (fail-stop). After Close the job is abandoned.
func (p *RollbackPool) enqueue(j rollbackJob) error {
	p.lifeMu.RLock()
	defer p.lifeMu.RUnlock()
	if p.closed {
		p.abandon(&j)
		return ErrRollbackClosed
	}
	select {
	case p.queue <- j:
		return nil
	default:
		err := p.s.fail(fmt.Errorf("rollback queue full at %d jobs", cap(p.queue)))
		p.failJob(&j, err)
		return err
	}
}

// work is one background goroutine: it runs queued rollbacks until ctx ends.
func (p *RollbackPool) work(ctx context.Context) {
	b, _ := p.bufs.Get().(*rollbackBuffers)
	for {
		select {
		case <-ctx.Done():
			p.bufs.Put(b)
			return
		case j := <-p.queue:
			if !p.driveContained(ctx, &j, b) {
				return // b may be mid-step: it is dropped, not pooled
			}
		}
	}
}

// errRollbackPanic is the cause of a fail-stop raised by a panic on a pool
// goroutine ([RollbackPool.driveContained]).
var errRollbackPanic = errors.New("undo: panic in a background rollback")

// driveContained runs [RollbackPool.drive] on a pool goroutine, which the
// library owns, and reports whether it returned normally. A panic (a
// rollback step calls the store's metrics backend) is recovered only to be
// reported, as CLAUDE.md allows for a library-owned goroutine (sprint 382
// D653): it is logged and counted ([metrics.Contained], counter
// undo.rollback.panics), the panic value and its stack go into the fail-stop
// error [RollbackPool.Err] and the undo store report, the job is failed — its
// Tx released, the store fail-stopped, the transaction left ABORTING for the
// next Open — and the goroutine exits. The process does not crash. A runtime.Goexit is
// treated in the same way: nobody would finish the job.
func (p *RollbackPool) driveContained(ctx context.Context, j *rollbackJob, b *rollbackBuffers) (ok bool) {
	defer func() {
		r := metrics.Ended(recover(), ok)
		if r == nil {
			return
		}
		err := metrics.Contained(r, "undo.rollback.panics", errRollbackPanic)
		// failJob reports through the metrics backend, the likely source of
		// the panic: a second panic there is discarded (containPanic),
		// because the job's state is settled before failJob's report and
		// this goroutine must not crash the process.
		containPanic(func() { p.failJob(j, err) })
	}()
	p.drive(ctx, j, b)
	return true
}

// containPanic runs fn and discards a panic it raises. It is used only by
// the undo store's contained goroutines ([RollbackPool.driveContained],
// [Purger.runContained]), for the reports of a panic already being contained.
func containPanic(fn func()) {
	defer func() { _ = recover() }() // see the doc comment: a report of an already-contained panic
	fn()
}

// drive runs j to completion, retrying a failed step with a bounded back-off;
// it abandons j when ctx ends (Close) and fail-stops after maxStepAttempts
// consecutive failures without progress. A step that finds no room ([pagecache.Saturated]:
// a full disk, above all) is repeated for as long as it takes: to stop the store would end
// its reads too, and an open would meet the same rollback (rmp #4045).
func (p *RollbackPool) drive(ctx context.Context, j *rollbackJob, b *rollbackBuffers) {
	var mine *error
	defer func() { // another rollback that still waits reports its own error again
		if mine != nil {
			p.retrying.CompareAndSwap(mine, nil)
		}
	}()
	wait := minRetryWait
	attempts := 0
	for {
		at := j.next
		err := p.walk(ctx, j, b)
		if err == nil {
			return
		}
		if ctx.Err() != nil && !j.ended && p.s.Err() == nil {
			p.abandon(j)
			return
		}
		if j.next != at {
			attempts, wait = 0, minRetryWait
		}
		if !pagecache.Saturated(err) {
			attempts++
		}
		if j.ended || p.fatal(err) || attempts >= maxStepAttempts {
			p.failJob(j, err)
			return
		}
		p.retries.Add(1)
		mine = &err
		p.retrying.Store(mine)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			p.abandon(j)
			return
		case <-t.C:
		}
		wait = min(2*wait, maxRetryWait)
	}
}

// Retrying returns the error of the last step that a running rollback repeats, or nil. Such a
// rollback holds its undo stream until the cause has gone. Safe for concurrent use.
func (p *RollbackPool) Retrying() error {
	if e := p.retrying.Load(); e != nil {
		return *e
	}
	return nil
}

// fatal reports whether err stops the rollback for good: the store failed or
// undo data is corrupt.
func (p *RollbackPool) fatal(err error) bool {
	return p.s.Err() != nil || errors.Is(err, pagefile.ErrCorrupt) || errors.Is(err, ErrTxState) ||
		errors.Is(err, ErrInvalidRecord)
}

// failJob ends j on a fail-stop error: the undo store is failed (if it is not
// already), the Tx released, and the error kept for [RollbackPool.Err]. The
// transaction stays ABORTING; with the store stopped, the next Open rolls it
// back.
func (p *RollbackPool) failJob(j *rollbackJob, err error) {
	ferr := fmt.Errorf("undo: rollback failed: %w", err)
	if !j.ended && j.tx != nil {
		ferr = fmt.Errorf("undo: rollback of %#x failed: %w", j.tx.txid, err)
		j.tx.Release()
	}
	j.tx = nil
	_ = p.s.fail(ferr) // the store's fail-stop error is reported by every later call
	p.failed.CompareAndSwap(nil, &ferr)
	p.failedCount.Add(1)
	metrics.IncCounter("undo.rollback.failures", 1)
}

// abandon releases j's Tx without ending its rollback: the transaction stays
// ABORTING in the active-transaction table with its undoNxtPtr, and the next
// Open rolls it back as a loser (3390 C14).
func (p *RollbackPool) abandon(j *rollbackJob) {
	if j.tx != nil && !j.ended {
		j.tx.Release()
	}
	j.tx = nil
	p.abandoned.Add(1)
}

// walk undoes j's records from j.next back to its TXHDR, one CLR per record,
// then ends the rollback. j.next advances after every step, so a failed walk
// resumes where it stopped.
func (p *RollbackPool) walk(ctx context.Context, j *rollbackJob, b *rollbackBuffers) error {
	s, tx := p.s, j.tx
	lg := &b.lg
	lg.bind(tx)
	for n := int64(0); ; n++ {
		if j.next == tx.txHdr {
			return p.end(ctx, j)
		}
		// Not MaxTxUndoBytes: a transaction of an earlier open may be larger than the bound
		// of this one (rmp #4057).
		if n > s.RecordBound() {
			return s.fail(corruptPtr(j.next, "rollback walk longer than the undo history: a cycle"))
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rec, err := s.Read(ctx, j.next, Expect{TxID: tx.txid}, &b.rec)
		if err != nil {
			return err
		}
		if rec.Kind == KindTxHdr {
			return s.fail(corruptPtr(j.next, "rollback walk met another transaction's TXHDR"))
		}
		prev, err := s.Prev(ctx, j.next, &b.walk)
		if err != nil {
			return err
		}
		if prev.IsNull() {
			return s.fail(corruptPtr(j.next, "rollback walk passed the start of its stream"))
		}
		err = p.step(ctx, j, lg, &rec, prev)
		// Counted after the step is recorded in j, so a panic raised by the
		// metrics backend leaves j resumable at the next record (D653).
		if j.next == prev {
			metrics.IncCounter("undo.rollback.steps", 1)
		}
		if err != nil {
			return err
		}
	}
}

// step undoes rec, whose predecessor is prev, and advances j.next to prev when
// rec is undone: when Restore succeeded, and also when it returned an error or
// panicked after it logged the step's CLR. The change and its undo-next pointer
// are then in the WAL, and what is left of a restore after its record, the
// merge of a B+tree leaf, changes no entry. The step must not run again: its
// target is no longer the version rec produced, which a restore reports as
// corruption (rmp #3957).
func (p *RollbackPool) step(ctx context.Context, j *rollbackJob, lg *CLRLogger, rec *Record, prev Ptr) error {
	lg.begin(rec.Ptr, prev)
	restored := false
	defer func() {
		logged := lg.end()
		if !restored && !logged {
			return
		}
		p.steps.Add(1)
		if logged {
			p.clrs.Add(1)
		}
		j.next = prev
	}()
	err := p.restorer.Restore(ctx, rec, lg)
	restored = err == nil
	return err
}

// endUnbegun ends a transaction that has logged no undo record, and so no TXHDR ([Tx.LogHeader]).
// The log does not know it and no record carries its txid, so there is nothing to undo and nothing to
// log. Purge would find its commit-status entry by the TXHDR, so the entry goes here (rmp #3973).
func (p *RollbackPool) endUnbegun(j *rollbackJob) error {
	txid := j.tx.txid
	j.ended = true
	j.tx.Release()
	j.tx = nil
	err := p.status.Abort(txid, p.clock.ReadTS())
	if err == nil {
		err = p.status.Forget(txid)
	}
	if err != nil {
		return p.s.fail(fmt.Errorf("end %#x, which logged nothing: %w", txid, err))
	}
	p.completed.Add(1)
	metrics.IncCounter("undo.rollback.completed", 1)
	return nil
}

// end logs END — the TXHDR set ROLLED_BACK, the active-transaction entry
// removed — then releases the stream in the undo store, records ABORTED(freeTS)
// in the commit-status table with freeTS read after END (3390 C10), and tells
// purge. Any failure after END is logged fail-stops the store (j.ended).
func (p *RollbackPool) end(ctx context.Context, j *rollbackJob) error {
	s, tx := p.s, j.tx
	tx.main = wal.AppendEndMain(tx.main[:0], uint64(tx.txHdr))
	if _, err := tx.logTxHdrState(ctx, wal.RecEnd, TxRolledBack, 0, 0); err != nil {
		return err
	}
	txid := tx.txid
	j.ended = true
	tx.Release()
	j.tx = nil
	if err := p.status.Abort(txid, p.clock.ReadTS()); err != nil {
		return s.fail(fmt.Errorf("abort %#x after its END record: %w", txid, err))
	}
	// Readers that begin from here on start above freeTS and do not pin the
	// entry (mvcc.Clock.Tick).
	p.clock.Tick()
	s.txEnded()
	p.completed.Add(1)
	metrics.IncCounter("undo.rollback.completed", 1)
	return nil
}
