package wal

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Full-page images and the checkpoint redo point of a [PagedVersion] writer
// (storage format §14.3, §15.2, §15.3; sprint 382 D13a, task 3412).
//
// A data page can tear when it is written back: neither APFS nor ext4 makes a
// 16 KiB write atomic. Recovery repairs a torn page from a full-page image
// (FPI): the first record that changes a page after the recovery start carries
// the whole page, so redo never applies a delta to a torn page. The writer owns
// the one value that decides which records need an image — the FPI horizon, P0
// of the latest begun checkpoint — and moves it only under its append lock, so
// a decision re-checked under that lock is atomic with respect to a checkpoint
// (PostgreSQL REL_18_7: RedoRecPtr is set at checkpoint start under the
// insertion locks, xlog.c; XLogInsertRecord re-checks it and asks the caller to
// re-assemble when a page now needs a backup, xlog.c:840-857; the test itself is
// needs_backup = page_lsn <= RedoRecPtr, xloginsert.c:604-625).
//
// The horizon and the recovery start are the same value: [Writer.BeginCheckpoint]
// returns P0 and sets the horizon to it before the checkpoint flushes any page,
// and [Writer.MarkCheckpoint] refuses a redo position above the horizon. Every
// change logged at or after the recovery start therefore carries an image on its
// page's first modification since that start (FINDING 4271 on task 3394).
//
// Stamp hints (the txid → commit-ts rewrite) need no image: they never dirty a
// clean page and are never logged (task 3385 DECISION 4201), so a page reaches
// disk only after a logged change, which this rule already covers.

// ErrRedoAboveHorizon is returned by [Writer.MarkCheckpoint] on a
// [PagedVersion] writer when the redo position is above [Writer.FPIHorizon]: a
// recovery started there could meet a delta on a page whose image precedes it.
var ErrRedoAboveHorizon = errors.New("wal: checkpoint redo position above the full-page-image horizon")

// NeedsImage reports whether a change to a page whose page LSN is pageLSN must
// be logged with a full-page image under the FPI horizon horizon: the page was
// last changed at or before the recovery start, so its on-disk copy may tear
// and no later record can repair it (storage format §14.3, §15.2). A page never
// changed by a record (pageLSN 0) always needs one, unless the caller logs it
// as WILL_INIT, which redo performs without reading the page.
func NeedsImage(pageLSN uint64, horizon int64) bool {
	return horizon >= 0 && pageLSN <= uint64(horizon)
}

// FPIHorizon returns the full-page-image horizon of the writer: P0 of the latest
// [Writer.BeginCheckpoint] (or [Writer.Truncate]), or, before the first one, the
// checkpoint redo position the control file held at open (0 for a fresh log).
// It never decreases.
//
// It is one atomic load and takes no lock, so a writer may read it under a page
// latch to take the provisional image decision; the decision is final only
// when [Writer.AppendRecordFPI] re-checks it under the append lock. Safe for
// concurrent use.
func (w *Writer) FPIHorizon() int64 { return w.fpiHorizon.Load() }

// InsertPos returns the log position the next appended frame will start at, as
// of some moment during the call. It is one atomic load and takes no lock.
//
// The value is a lower bound of the start of any record the caller appends
// afterwards (positions only grow while the writer is healthy), which makes it
// the recLSN a page writer records when it dirties a clean frame, before it
// reserves the change's record (storage format §15.1; pagecache
// FrameTable.MarkDirty). It may lag a concurrent append, which only makes that
// recLSN conservative. Safe for concurrent use.
func (w *Writer) InsertPos() int64 { return w.insertPos.Load() }

// BeginCheckpoint starts a fuzzy checkpoint of a [PagedVersion] writer (storage
// format §15.3 step 1): under the append lock it reads the insert position P0,
// sets the FPI horizon to P0 and returns P0. Every record appended after the
// call is decided against the new horizon, so a page changed after P0 is logged
// with an image on its first change, before the checkpoint flushes anything.
//
// The checkpoint then flushes every frame whose recLSN is below P0, appends its
// CHECKPOINT record with redoLSN = P0, makes it durable, and passes P0 to
// [Writer.MarkCheckpoint]. A checkpoint abandoned after BeginCheckpoint leaves
// the horizon raised, which costs only extra images until the next one.
//
// It returns [ErrNotPaged] on a writer that is not a [PagedVersion] writer,
// [ErrWriterClosed] after Close, and the sticky error of a poisoned writer.
// Safe for concurrent use.
func (w *Writer) BeginCheckpoint() (int64, error) {
	if w.frameVersion != PagedVersion {
		return 0, ErrNotPaged
	}
	if w.closed.Load() {
		return 0, ErrWriterClosed
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.syncErr != nil {
		return 0, w.syncErr
	}
	p0 := w.appendedPos
	w.fpiHorizon.Store(p0)
	return p0, nil
}

// AppendRecordFPI appends one v5 record whose full-page-image decisions depend
// on the FPI horizon, and returns its LSN (the position immediately after its
// frame, storage format §14.1).
//
// build assembles the record for a given horizon — each block that is not
// WILL_INIT carries an image iff [NeedsImage](its page LSN, horizon) — and
// returns the encoded record ([EncodeRecord]). AppendRecordFPI calls it first
// with the current horizon, outside the append lock; then, under the lock, if a
// checkpoint has moved the horizon since, it calls build again with the new
// value before appending, so the record that is appended was decided against
// the horizon in force at its reservation (PostgreSQL re-assembles the same
// way, xlog.c:840-857). The re-assembly happens at most once per call and only
// when a checkpoint began in between.
//
// The caller holds the exclusive latch of every page the record changes for the
// whole call, has already applied the change to those pages (an image is the
// page after the change), and stores the returned LSN as their page LSN before
// it releases the latches. build may run under the writer's append lock: it
// must not call any method of this Writer, must not block, and must return a
// slice that stays unmodified until AppendRecordFPI returns. Its error is
// returned unchanged and nothing is appended.
//
// A failure after the pages were changed is fail-stop for the caller: the
// change is in memory but not in the log, so the pages must not be written back
// (the writer's own append failures poison it, see [Writer.AppendRun]).
//
// It returns [ErrNotPaged] on a writer that is not a [PagedVersion] writer.
// Safe for concurrent use.
func (w *Writer) AppendRecordFPI(build func(horizon int64) ([]byte, error)) (int64, error) {
	if w.frameVersion != PagedVersion {
		metrics.IncCounter("store.wal.AppendRecordFPI.errors", 1)
		return 0, ErrNotPaged
	}
	h := w.fpiHorizon.Load()
	rec, err := build(h)
	if err != nil {
		return 0, err
	}
	var lsn int64
	_, err = w.AppendRecordRun(func(emit func([]byte) (int64, error)) error {
		// The horizon moves only under w.mu, which AppendRecordRun holds for
		// the whole of this function: the value read here is the one in force
		// at the reservation.
		if cur := w.fpiHorizon.Load(); cur != h {
			metrics.IncCounter("store.wal.AppendRecordFPI.reassembled", 1)
			var berr error
			if rec, berr = build(cur); berr != nil {
				return berr
			}
		}
		var eerr error
		lsn, eerr = emit(rec)
		return eerr
	})
	if err != nil {
		return 0, err
	}
	return lsn, nil
}
