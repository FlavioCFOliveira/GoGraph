package undo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Back-link cut (storage format amendment, sprint 382 DECISION 542, task 3436
// FINDING 4596).
//
// An UPDATE record R2 whose write overwrote a version V1 keeps V1's record
// header as its prevHeader; prevHeader.undoPtr (record offset 40) links R2 to
// the UPDATE record R1 that holds V1's predecessor V0. When the transaction
// that wrote V1 is purged after a later writer already replaced V1, purge
// frees what V0 alone referenced and cuts that link — prevHeader.undoPtr := 0
// — in the same PURGE REMOVE record. No snapshot needs V0 any more (its
// writer's commit ts is at or below the horizon), so a reader that reaches V1
// through R2 sees the end of the chain. The cut is the purge's idempotency
// marker: a re-run after a crash finds no record linking to R1 and changes
// nothing. It is the one in-place change an undo record ever receives after
// its append, and it is logged (a PUT op on the undo page).

// backLinkOff is the offset of prevHeader.undoPtr inside an UPDATE record:
// prevHeader starts at 32 (§13.3) and its undoPtr is its second word (§7.1).
const backLinkOff = 40

// ErrBackLinkGone reports a cut whose link no longer names the expected
// record (already cut, or the record changed): nothing was changed.
var ErrBackLinkGone = errors.New("undo: back-link no longer names the expected record")

// BackLinkCut is a latched back-link cut: [Store.CutBackLink] latches and
// checks it, [BackLinkCut.Apply] changes the frame and yields the undo page's
// change to put in the caller's WAL record, and [BackLinkCut.Release]
// releases the latch after logging.
//
// A BackLinkCut is owned by the goroutine that made it; it is not safe for
// concurrent use.
type BackLinkCut struct {
	// Change is the undo page's change after Apply: one PUT of 8 zero bytes
	// at the field.
	Change pagecache.PageChange
	at     Ptr
	frame  uint32
	off    int
	ops    wal.OpBuffer
	held   bool
}

// Apply stores 0 in the latched field with an atomic store (§1.3) after
// calling BeginChange on the frame, and sets c.Change. It cannot fail: every
// check ran in CutBackLink.
func (c *BackLinkCut) Apply(s *Store) {
	s.logger.ResetOps(&c.ops)
	var zero [8]byte
	c.ops.Put(uint16(c.off+backLinkOff), zero[:]) //nolint:gosec // G115: off < PageSize - UpdateFixedBytes (checked by CutBackLink)
	ops, _ := c.ops.Bytes()                       // the PUT is inside the page body by CutBackLink's checks
	s.logger.BeginChange(c.frame)
	atomic.StoreUint64(&s.arena.Words(c.frame)[(c.off+backLinkOff)/8], 0)
	s.lastCut.Store(uint64(c.at)) // for the image that purge holds ([Purger.takeCuts])
	s.cuts.Add(1)
	c.Change = pagecache.PageChange{Frame: c.frame, Ops: ops}
}

// Release releases the undo page's exclusive latch. It is idempotent.
func (c *BackLinkCut) Release(s *Store) {
	if c.held {
		s.frames.ExclusiveRelease(c.frame)
		c.held = false
	}
}

// CutBackLink latches the undo page of the UPDATE record at p exclusively and
// checks, changing nothing, that it is an UPDATE record of transaction txid on
// targetKind/targetID whose prevHeader.undoPtr equals want. It returns with
// the latch held in c: the caller latches its later pages, calls c.Apply once
// every check of its record passed, adds c.Change to its PURGE REMOVE record
// and calls c.Release after logging (or Release alone to abandon). The latch
// order is the caller's (§15.1: data and dynamic pages, then undo pages, then
// space-map pages).
//
// It returns [ErrBackLinkGone], holding nothing, when the field no longer
// equals want, and a *[CorruptError] (fail-stop) when the record at p is not
// the expected UPDATE record.
func (s *Store) CutBackLink(ctx context.Context, p Ptr, txid uint64, targetKind TargetKind, targetID uint64, want Ptr, c *BackLinkCut) error {
	if err := s.Err(); err != nil {
		return err
	}
	if c.held {
		return fmt.Errorf("%w: back-link cut still holds a latch", ErrInvalidConfig)
	}
	if err := s.checkPtr(p); err != nil {
		return s.fail(err)
	}
	page, off := p.Page(), int(p.Offset())
	f, err := s.latchX(ctx, page)
	if err != nil {
		return err
	}
	defer func() {
		if !c.held {
			s.frames.ExclusiveRelease(f)
		}
	}()
	var hdr [8]uint64
	s.arena.CopyWords(f, 0, hdr[:])
	pi, err := pageInfo(&hdr, page)
	if err != nil {
		return s.fail(err)
	}
	if UpdateFixedBytes > int(pi.Header.Lower)-off {
		return s.fail(corruptPtr(p, "back-link cut beyond the page's appended bytes"))
	}
	var w [UpdateFixedBytes / 8]uint64
	s.arena.CopyWords(f, off/8, w[:])
	n := int(w[0] >> 32)
	if n < UpdateFixedBytes || n%8 != 0 || n > MaxRecordBytes || n > int(pi.Header.Lower)-off {
		return s.fail(corruptPtr(p, "back-link cut on a record of invalid size"))
	}
	var b [UpdateFixedBytes]byte
	for i, v := range w {
		binary.LittleEndian.PutUint64(b[8*i:], v)
	}
	switch {
	case Kind(b[0]) != KindUpdate:
		return s.fail(corruptPtr(p, "back-link cut on a record that is not an UPDATE"))
	case binary.LittleEndian.Uint64(b[8:]) != txid || TargetKind(b[20]) != targetKind || binary.LittleEndian.Uint64(b[24:]) != targetID:
		return s.fail(corruptPtr(p, "back-link cut on an UPDATE of another transaction or target"))
	case Ptr(binary.LittleEndian.Uint64(b[backLinkOff:])) != want:
		return ErrBackLinkGone
	}
	c.Change = pagecache.PageChange{}
	c.at, c.frame, c.off, c.held = p, f, off, true
	return nil
}

// CurrentBackLink returns the back-link the undo page holds now for rec, the
// UPDATE record of the open rollback step: rec.BackLink(), or 0 when purge has
// cut it since rec was copied out. A restore calls it while it holds the
// exclusive latch of the record page it restores; purge holds that latch when
// it cuts a link of an uncommitted writer, so the answer stands until the
// restore releases it, and the restored version never names a purged record
// (rmp #3942). It reads the undo page after the record's data pages, the order
// of format §15.1, and holds no latch when it returns. Any other value is a
// *[CorruptError] (fail-stop); page-cache errors and ctx's are returned as they
// are.
func (l *CLRLogger) CurrentBackLink(ctx context.Context, rec *Record) (Ptr, error) {
	want := rec.BackLink()
	if want.IsNull() {
		return 0, nil
	}
	var hdr [8]uint64
	var w [1]uint64
	if err := l.s.copyWords(ctx, rec.Ptr.Page(), (int(rec.Ptr.Offset())+backLinkOff)/8, w[:], &hdr); err != nil {
		return 0, err
	}
	link := Ptr(w[0])
	if link != want && !link.IsNull() {
		return 0, l.s.fail(corruptPtr(rec.Ptr, "back-link changed to another record under rollback"))
	}
	return link, nil
}

// BackLink returns the prevHeader.undoPtr of an UPDATE record (the record
// holding the predecessor of the version r replaced), or 0.
func (r *Record) BackLink() Ptr {
	if r.Kind != KindUpdate {
		return 0
	}
	return Ptr(r.PrevHeader[1])
}
