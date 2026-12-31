package pagecache

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Logging a page change with full-page images (sprint 382 task 3412, D13a;
// docs/storage-format-v1.md §14.3, §15.1, §15.2). Inside the exclusive latch of
// every page a change touches, a writer:
//
//  1. calls [PageLogger.BeginChange] on each frame before changing it, which
//     dirties a clean frame with recLSN = the WAL insert position read now;
//  2. applies the change to the frames;
//  3. calls [PageLogger.LogWith] (or [PageLogger.Log]), which decides per page
//     whether the record carries a full-page image (page LSN ≤ FPI horizon,
//     PostgreSQL needs_backup, xloginsert.c:604-625, REL_18_7), re-checks that
//     decision at the WAL reservation, appends the record, and sets every
//     changed page's LSN to the record's LSN;
//  4. releases the latches.
//
// Before step 1, holding no latch, the writer takes WAL buffer credits with
// [wal.Writer.AcquireCredits] for the records it is about to log (§15.1), so
// the append in step 3 never waits.
//
// Recovery's use of the images is task 3447's; the checkpoint that moves the
// horizon is the fuzzy-checkpoint task's ([wal.Writer.BeginCheckpoint]).

// ErrFrameUnbound reports a [PageChange] whose frame holds no page: the caller
// did not hold the exclusive latch of a bound frame.
var ErrFrameUnbound = errors.New("pagecache: frame holds no page")

// Full-page-image metrics (sprint 382 task 3472, catalogue need N89). A logged
// record's images are counted with striped atomics after its append, never
// through the metrics backend: [PageLogger.LogWith] runs under exclusive page
// latches. [PageLogger.Publish] emits the counts as deltas:
//
//   - store.pagecache.fpi.images (counter): full-page images written to the WAL;
//   - store.pagecache.fpi.bytes (counter): their bytes in the WAL, each image
//     [wal.PageSize] minus its elided hole (block headers excluded).
const (
	metricFPIImages = "store.pagecache.fpi.images"
	metricFPIBytes  = "store.pagecache.fpi.bytes"
)

// FPIStats is a snapshot of a [PageLogger]'s full-page-image counters,
// cumulative since NewPageLogger, which [PageLogger.Publish] emits as the
// store.pagecache.fpi.images and store.pagecache.fpi.bytes counters. It is a
// plain value.
type FPIStats struct {
	// Images counts full-page images in logged records.
	Images uint64
	// Bytes totals their image bytes, holes elided.
	Bytes uint64
}

// PageLogger appends the WAL record of a page change, deciding full-page images
// against the WAL's FPI horizon and stamping the page LSN of every changed
// frame. Its only mutable state is its full-page-image counters.
//
// PageLogger is safe for concurrent use by any number of goroutines; each call
// requires the exclusive latch of the frames it names, and a [LogBuffer] owned by
// the calling goroutine. [PageLogger.Stats] and [PageLogger.Publish] may be
// called from any goroutine.
type PageLogger struct {
	arena  *Arena
	frames *FrameTable
	log    *wal.Writer

	images, imageBytes stripedCounter

	// stopPager is the Pager a panic inside LogWith fail-stops
	// ([PageLogger.StopPagerOnPanic]); nil leaves the Pager running.
	stopPager atomic.Pointer[Pager]
	// logFault, when set, runs inside the WAL append of every record,
	// before the record is assembled. Test-only seam (sprint 382 D658).
	logFault atomic.Pointer[func()]

	pubMu sync.Mutex
	last  FPIStats // guarded by pubMu: the counts published last
}

// NewPageLogger returns the logger of the frames of arena a, described by t,
// into the paged write-ahead log w. It fails with an error wrapping
// [ErrInvalidConfig] when the arena's page size is not [wal.PageSize], t does
// not describe a's frames, or w is not a [wal.PagedVersion] writer.
func NewPageLogger(a *Arena, t *FrameTable, w *wal.Writer) (*PageLogger, error) {
	switch {
	case a == nil || t == nil || w == nil:
		return nil, fmt.Errorf("%w: nil arena, frame table or WAL writer", ErrInvalidConfig)
	case a.PageSize() != wal.PageSize:
		return nil, fmt.Errorf("%w: arena page size %d, WAL images are %d bytes", ErrInvalidConfig, a.PageSize(), wal.PageSize)
	case t.NumFrames() != a.NumFrames():
		return nil, fmt.Errorf("%w: frame table of %d frames for an arena of %d", ErrInvalidConfig, t.NumFrames(), a.NumFrames())
	case w.FrameVersion() != wal.PagedVersion:
		return nil, fmt.Errorf("%w: WAL writer stamps frame version %d, want %d", ErrInvalidConfig, w.FrameVersion(), wal.PagedVersion)
	}
	return &PageLogger{arena: a, frames: t, log: w}, nil
}

// BeginChange marks frame f dirty before its change is applied and logged. The
// caller holds f's exclusive latch. A clean frame gets recLSN = the WAL insert
// position read now, a lower bound of the start of the record the caller is
// about to append (storage format §15.1, [FrameTable.MarkDirty]); a dirty frame
// keeps its recLSN. It reports whether the frame was clean.
func (l *PageLogger) BeginChange(f uint32) bool {
	return l.frames.MarkDirty(f, uint64(l.log.InsertPos())) //nolint:gosec // G115: WAL positions are non-negative
}

// ResetOps empties the op buffer o for a change that l will log
// ([wal.OpBuffer.ResetFor]): in the log of an in-memory graph, which keeps no
// record, the ops are checked and not encoded. Safe for concurrent use with
// distinct o.
func (l *PageLogger) ResetOps(o *wal.OpBuffer) { o.ResetFor(l.log) }

// PageChange is one page of a [PageRecord]: the frame holding it and the op
// stream that redoes the change on the page as it was before.
//
// A PageChange is a plain value borrowed by [PageLogger.Log]; it is not safe for
// concurrent mutation.
type PageChange struct {
	// Ops is the change's op stream (built with a [wal.OpBuffer]). It is logged
	// unless the page is logged as a full-page image instead. It is empty when
	// the log keeps no record ([PageLogger.ResetOps]).
	Ops []byte
	// Frame is the frame holding the page; the caller holds its exclusive
	// latch, and its binding names the page.
	Frame uint32
	// WillInit marks a change whose Ops start with INIT: redo rebuilds the page
	// without reading it, so it never needs an image (PostgreSQL
	// REGBUF_WILL_INIT implies REGBUF_NO_IMAGE).
	WillInit bool
}

// PageRecord is one record to log with [PageLogger.Log]: a v5 record whose
// blocks are its page changes, in latch order.
//
// A PageRecord is a plain value borrowed by [PageLogger.Log]; it is not safe for
// concurrent mutation.
type PageRecord struct {
	// Main is the record's main data (built with the wal main-data encoders).
	Main    []byte
	Changes []PageChange
	TxID    uint64
	Type    wal.RecordType
}

// LogBuffer holds the reusable buffers [PageLogger.Log] assembles a record in:
// the block list and the encoded record. It keeps the capacity of the largest
// record logged through it, at most [wal.MaxBlocks] images plus their ops and
// main data.
//
// A LogBuffer is owned by one goroutine at a time; it is not safe for
// concurrent use. The zero value is ready to use.
type LogBuffer struct {
	blocks []wal.Block
	rec    []byte
}

// Log appends r as one v5 record and returns its LSN, after storing that LSN as
// the page LSN of every frame r changes (storage format §14.1, §15.1).
//
// The caller holds the exclusive latch of every frame in r.Changes, called
// [PageLogger.BeginChange] on each, and has already applied the changes, so
// each frame holds the page after the change and still carries the page LSN of
// before it. For each change that is not WillInit, the block carries a
// full-page image of the frame — with the page's free hole [lower, upper)
// elided — iff that page LSN is at or below the WAL's FPI horizon, and its op
// stream otherwise (§14.3). The decision is taken with the horizon read now and
// re-taken if a checkpoint moved the horizon before the WAL reservation
// ([wal.Writer.AppendRecordFPIWith]), so a page changed after a checkpoint
// began is always logged with an image on its first change.
//
// An error leaves every page LSN unchanged and the record unlogged. The changes
// are then in the frames but not in the log: the caller must treat it as
// fail-stop and never write those frames back.
//
// Log takes the record's WAL buffer space at the call and may wait for the WAL
// to be written while the caller holds its latches; [PageLogger.LogWith] with
// credits taken before the latches does not.
func (l *PageLogger) Log(buf *LogBuffer, r *PageRecord) (int64, error) {
	return l.LogWith(nil, buf, r)
}

// LogWith is [PageLogger.Log] with the record's WAL buffer space taken first
// from c, which the caller filled with [wal.Writer.AcquireCredits] before it
// latched any page (storage format §15.1, 3390 C6, C8): while c covers the
// record, the append never waits. A nil c is Log. c is owned by the calling
// goroutine.
func (l *PageLogger) LogWith(c *wal.Credits, buf *LogBuffer, r *PageRecord) (int64, error) {
	for i := range r.Changes {
		if l.frames.Binding(r.Changes[i].Frame) == Unbound {
			return 0, fmt.Errorf("%w: frame %d (change %d)", ErrFrameUnbound, r.Changes[i].Frame, i)
		}
	}
	done := false
	defer func() {
		if !done {
			l.panicked()
		}
	}()
	lsn, err := l.log.AppendRecordFPIWith(c, func(horizon int64) ([]byte, error) {
		if f := l.logFault.Load(); f != nil {
			(*f)() // test seam (D658); nil in production
		}
		return l.assemble(buf, r, horizon)
	})
	if err != nil {
		done = true
		buf.dropBlocks()
		return 0, err
	}
	for i := range r.Changes {
		// Word 0 of the page is its little-endian page LSN (§4.1, §1.2); an
		// atomic store, because optimistic readers may be copying the frame.
		atomic.StoreUint64(&l.arena.Words(r.Changes[i].Frame)[0], uint64(lsn)) //nolint:gosec // G115: WAL positions are non-negative
	}
	// buf holds the blocks of the assembly that was appended (the last one).
	for i := range buf.blocks {
		if b := &buf.blocks[i]; b.Image != nil {
			l.images.add(1)
			l.imageBytes.add(uint64(wal.PageSize - int(b.HoleBytes))) //nolint:gosec // G115: HoleBytes < PageSize
		}
	}
	buf.dropBlocks()
	done = true
	return lsn, nil
}

// dropBlocks clears the references the last assembly left in buf: an image
// block aliases its arena frame and an op block the caller's op stream, and a
// LogBuffer lives on in the pooled objects of the store that owns it. Kept,
// they hold the arena (a Go-heap allocation in the race build) and the op
// buffers reachable after the store is closed, for as long as the pool keeps
// the buffer (rmp #3620). The backing array is kept for reuse.
func (buf *LogBuffer) dropBlocks() {
	clear(buf.blocks)
	buf.blocks = buf.blocks[:0]
	if cap(buf.rec) > wal.MaxSMORecordBytes {
		buf.rec = nil // a COMMIT with very many count deltas; it must not stay in a pool
	}
}

// StopPagerOnPanic makes a panic inside [PageLogger.LogWith] fail-stop p
// (sprint 382 D658). The record's frames then hold a change the log may lack,
// under latches the panicking caller may never release: a stopped Pager
// writes no page back ([Pager.WriteBack] refuses at once, so the checkpoint
// and Close neither wait on those latches nor write the change), and every
// later operation is refused with an error wrapping [ErrFailed]. The panic
// propagates. Call it once, before the logger is shared.
func (l *PageLogger) StopPagerOnPanic(p *Pager) { l.stopPager.Store(p) }

// panicked is LogWith's settlement of a panic raised before the record's
// LSN was stamped.
func (l *PageLogger) panicked() {
	if p := l.stopPager.Load(); p != nil {
		_ = p.fail(errLogPanic) // recorded as the Pager's fail-stop cause; the panic propagates
	}
}

// errLogPanic is the fail-stop cause of a panic inside [PageLogger.LogWith].
var errLogPanic = errors.New("pagecache: panic while logging a page change; its frames may hold an unlogged change")

// Stats returns the full-page-image counters. It takes no lock.
func (l *PageLogger) Stats() FPIStats {
	return FPIStats{Images: l.images.load(), Bytes: l.imageBytes.load()}
}

// Publish emits the counts accumulated since the previous publication through
// the current internal/metrics backend, and returns the cumulative counts. Calls
// are serialised; one Publish caller (a metrics.Publisher) is expected per
// logger, since two would split the deltas between them, not duplicate them.
func (l *PageLogger) Publish() FPIStats {
	l.pubMu.Lock()
	defer l.pubMu.Unlock()
	s := l.Stats()
	if s.Images > l.last.Images {
		metrics.IncCounter(metricFPIImages, s.Images-l.last.Images)
	}
	if s.Bytes > l.last.Bytes {
		metrics.IncCounter(metricFPIBytes, s.Bytes-l.last.Bytes)
	}
	l.last = s
	return s
}

// assemble encodes r into buf with every image decided against horizon.
func (l *PageLogger) assemble(buf *LogBuffer, r *PageRecord, horizon int64) ([]byte, error) {
	blocks := buf.blocks[:0]
	for i := range r.Changes {
		c := &r.Changes[i]
		b := l.frames.Binding(c.Frame)
		blk := wal.Block{FileKind: b.File(), PageNo: b.Page(), WillInit: c.WillInit, Ops: c.Ops}
		if !c.WillInit {
			var hw [4]uint64
			l.arena.CopyWords(c.Frame, 0, hw[:])
			h := pagefile.HeaderFromWords(hw)
			if wal.NeedsImage(h.LSN, horizon) {
				// The X holder is the frame's only writer, so a plain read of
				// its bytes cannot race: concurrent optimistic readers only
				// load (§1.3), and S holders (write-back, hints) are excluded.
				blk.Image = l.arena.Frame(c.Frame)
				blk.Ops = nil
				if h.Lower >= pagefile.PageHeaderBytes && h.Lower < h.Upper && int(h.Upper) <= wal.PageSize &&
					h.Lower%8 == 0 && h.Upper%8 == 0 {
					blk.HoleOffset, blk.HoleBytes = h.Lower, h.Upper-h.Lower
				}
			}
		}
		blocks = append(blocks, blk)
	}
	buf.blocks = blocks
	rec, err := wal.EncodeRecord(buf.rec[:0], &wal.Record{Type: r.Type, TxID: r.TxID, Blocks: blocks, Main: r.Main})
	if err != nil {
		return nil, err
	}
	buf.rec = rec
	return rec, nil
}
