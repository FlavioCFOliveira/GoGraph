package storecheck

import (
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// undoPage is one undo page a stream walk reached.
type undoPage struct {
	stream int
	seq    uint64
	lower  int
	// liveFrom is the offset of the page's first live record; PageSize when
	// the page holds none.
	liveFrom int
}

// undoRec is one live undo record: at or after its stream's head.
type undoRec struct {
	ptr      undo.Ptr
	bytes    int
	kind     undo.Kind
	txid     uint64
	state    undo.TxState
	commitTS uint64
}

// streamInfo is one non-empty stream of the undo directory.
type streamInfo struct {
	entry undo.DirEntry
	page  uint64
	off   int
	// recs are the stream's live records in append order.
	recs []undoRec
	// purged reports that purge freed pages past the head (D646): it has finished
	// the transaction whose records precede the first TXHDR in recs.
	purged bool
}

// checkUndo checks the stream directory (§13.2) and walks every non-empty
// stream's pages (§13.1) and record frames (§13.3).
func (c *checker) checkUndo() error {
	s := c.s2
	s.undoPages = map[uint64]undoPage{}
	s.streams = map[int]streamInfo{}
	const k = pagefile.FileKindUndo
	var dp page
	cur := uint64(0)
	for st := range undo.MaxStreams {
		if err := c.tick(); err != nil {
			return err
		}
		pg, off := undo.DirLocation(st)
		if !c.usable(k, pg) {
			continue
		}
		if pg != cur {
			if err := c.readPage(k, pg, &dp); err != nil {
				return err
			}
			cur = pg
		}
		var w [4]uint64
		for j := range w {
			w[j] = binary.LittleEndian.Uint64(dp[off+8*j:])
		}
		e, err := undo.DecodeDirEntry(w, pg)
		if err != nil {
			c.addPage(KindUndo, k, pg, int64(off), "stream %d directory entry: %v", st, err)
			continue
		}
		if e.Head == 0 && e.TailPage == 0 {
			continue
		}
		n := c.pages[k]
		if e.Head.Page() >= n || e.TailPage == 0 || e.TailPage >= n || e.FreeFrom >= n {
			c.addPage(KindUndo, k, pg, int64(off), "stream %d directory entry points outside undo.bin (%d pages): head %d:%d tail %d free-from %d",
				st, n, e.Head.Page(), e.Head.Offset(), e.TailPage, e.FreeFrom)
			continue
		}
		info := streamInfo{entry: e, page: pg, off: off}
		c.walkStream(st, &info)
		s.streams[st] = info
	}
	return nil
}

// walkStream walks the pages of stream st from its oldest unfreed page to
// its tail.
func (c *checker) walkStream(st int, info *streamInfo) {
	const k = pagefile.FileKindUndo
	e := info.entry
	name := fmt.Sprintf("undo stream %d", st)
	pg := e.FreeFrom
	if pg == 0 {
		pg = e.Head.Page()
	}
	var (
		p        page
		prev     uint64
		prevSeq  uint64
		sawHead  bool
		deferred bool
	)
	for step := uint64(0); ; step++ {
		if step >= c.pages[k] || pg == 0 || pg >= c.pages[k] || pagefile.IsReservedPage(k, pg) {
			c.addPage(KindUndo, k, info.page, int64(info.off), "%s: page chain leaves undo.bin at page %d after %d pages", name, pg, step)
			return
		}
		if !c.claim(k, pg, name) {
			return
		}
		c.checkReachedCode(k, pg, name, false)
		if c.typeOf(k, pg) != pagefile.PageTypeUndo {
			c.addPage(KindUndo, k, pg, 12, "%s: page of type %d in the stream", name, c.typeOf(k, pg))
			return
		}
		if err := c.readPage(k, pg, &p); err != nil {
			c.addPage(KindUndo, k, pg, -1, "%s: read: %v", name, err)
			return
		}
		var w [8]uint64
		for j := range w {
			w[j] = binary.LittleEndian.Uint64(p[8*j:])
		}
		pi := undo.DecodePageInfo(&w)
		if err := pi.Validate(pg); err != nil {
			c.addPage(KindUndo, k, pg, 32, "%s: %v", name, err)
			return
		}
		switch {
		case int(pi.Stream) != st:
			c.addPage(KindUndo, k, pg, 56, "%s: page belongs to stream %d", name, pi.Stream)
			return
		case step > 0 && (pi.Seq != prevSeq+1 || pi.Prev != prev):
			c.addPage(KindUndo, k, pg, 32, "%s: sequence %d prev %d, want %d and %d", name, pi.Seq, pi.Prev, prevSeq+1, prev)
		case step == 0 && pi.Seq > e.HeadPageSeq:
			deferred, info.purged = true, true // D646: the head's page is free; every walked page is live
		}
		liveFrom, headOff := pageSize, -1 // no live record; no head
		switch {
		case deferred || pi.Seq > e.HeadPageSeq:
			liveFrom = 64
		case pi.Seq == e.HeadPageSeq:
			if pg != e.Head.Page() {
				c.addPage(KindUndo, k, pg, 32, "%s: page has the head sequence %d but the head is on page %d", name, pi.Seq, e.Head.Page())
			}
			sawHead, liveFrom, headOff = true, int(e.Head.Offset()), int(e.Head.Offset())
		}
		c.s2.undoPages[pg] = undoPage{stream: st, seq: pi.Seq, lower: int(pi.Header.Lower), liveFrom: liveFrom}
		c.parseUndoPage(st, pg, &p, &pi, liveFrom, headOff, info)
		if pg == e.TailPage {
			if pi.Next != 0 {
				c.addPage(KindUndo, k, pg, 48, "%s: tail page has next page %d", name, pi.Next)
			}
			break
		}
		if pi.Next == 0 {
			c.addPage(KindUndo, k, pg, 48, "%s: chain ends before the tail page %d", name, e.TailPage)
			return
		}
		prev, prevSeq, pg = pg, pi.Seq, pi.Next
	}
	if !sawHead && !deferred {
		c.addPage(KindUndo, k, info.page, int64(info.off), "%s: head page %d (sequence %d) not on the page chain", name, e.Head.Page(), e.HeadPageSeq)
	}
}

// parseUndoPage checks the record frames of one undo page (§13.3) and keeps
// the records at or after liveFrom; headOff is the head's offset on the
// head page (-1 elsewhere), which must name a TXHDR or the free offset.
func (c *checker) parseUndoPage(st int, pg uint64, p *page, pi *undo.PageInfo, liveFrom, headOff int, info *streamInfo) {
	const k = pagefile.FileKindUndo
	lower := int(pi.Header.Lower)
	le := binary.LittleEndian
	count, firstTx, headOK := 0, 0, headOff < 0 || headOff == lower
	for off := undo.PageHeaderBytes; off < lower; {
		if lower-off < undo.FrameBytes+8 {
			c.addPage(KindUndo, k, pg, int64(off), "stream %d: %d trailing bytes below lower %d", st, lower-off, lower)
			return
		}
		kind, n := undo.Kind(p[off]), int(le.Uint32(p[off+4:]))
		switch {
		case le.Uint16(p[off+2:]) != 0 || n < undo.FrameBytes+8 || n%8 != 0 || n > lower-off:
			c.addPage(KindUndo, k, pg, int64(off), "stream %d: record frame of %d bytes (header %#x) beyond lower %d", st, n, le.Uint64(p[off:]), lower)
			return
		case le.Uint64(p[off+n-8:]) != uint64(n):
			c.addPage(KindUndo, k, pg, int64(off+n-8), "stream %d: record trailer %d, header says %d", st, le.Uint64(p[off+n-8:]), n)
			return
		case kind < undo.KindTxHdr || kind > undo.KindChainAlloc:
			c.addPage(KindUndo, k, pg, int64(off), "stream %d: record kind %d", st, kind)
			return
		}
		txid := le.Uint64(p[off+8:])
		if txid < mvcc.TxIDBase || mvcc.TxIDStream(txid) != st {
			c.addPage(KindUndo, k, pg, int64(off+8), "stream %d: record txid %#x is not a transaction of the stream", st, txid)
		}
		if kind == undo.KindTxHdr && firstTx == 0 {
			firstTx = off
		}
		if off == headOff {
			headOK = true
			if kind != undo.KindTxHdr {
				c.addPage(KindUndo, k, pg, int64(off), "stream %d: head names a record of kind %d, want TXHDR", st, kind)
			}
		}
		if off >= liveFrom {
			r := undoRec{ptr: undo.MakePtr(pg, uint16(off)), bytes: n, kind: kind, txid: txid}
			if kind == undo.KindTxHdr && n == undo.TxHdrBytes {
				r.commitTS = le.Uint64(p[off+16:])
				r.state = undo.TxState(p[off+32])
			}
			info.recs = append(info.recs, r)
		}
		count++
		off += n
	}
	if count != int(pi.Header.ItemCount) {
		c.addPage(KindUndo, k, pg, 28, "stream %d: itemCount %d, page holds %d records", st, pi.Header.ItemCount, count)
	}
	if int(pi.FirstTxHdrOff) != firstTx {
		c.addPage(KindUndo, k, pg, 60, "stream %d: firstTxHdrOff %d, first TXHDR at %d", st, pi.FirstTxHdrOff, firstTx)
	}
	if !headOK {
		c.addPage(KindUndo, k, pg, int64(headOff), "stream %d: head offset %d is not a record boundary", st, headOff)
	}
}
