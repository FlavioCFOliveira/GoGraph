package wal

import (
	"errors"
	"io"
)

// redostart.go — where an open begins to read a paged log.
//
// Recovery uses no frame below the redo point of the last checkpoint. The segment that holds the
// redo point begins with such frames, up to a whole segment of them. The two readers of an open, the
// writer that looks for the end of the log and recovery, therefore begin at the redo point.
//
// What they give up is damage of the frames below it, which is damage of bytes that no result can come
// from. Every other reader ([OpenLogCtx]) still reads the segment from its start, so gograph-check finds
// it. Three checks below the redo point stay: the header of the segment and its first frame, because
// they give the position of everything in it, and the header of the frame before the redo point,
// because the first frame that is read is linked to it.
//
// Both look at one frame after the other, so all frames are read into the same memory: the payload of a
// frame is valid until the next one is taken.
//
// The shortcut is taken only when these headers are intact and fit. In every other case the log is
// read from the start of the segment, and gives the answer that it has always given.

// redoStart returns the file offset of the frame at the redo point in the first retained segment, and the
// position of the frame before it. ok is false when the segment has to be read from its start.
func (l *Log) redoStart() (off, prevPos int64, ok bool) {
	if !l.fromRedo || l.fam != familyPaged || len(l.list.segs) == 0 {
		return 0, 0, false
	}
	i := l.list.start
	first, redo := l.list.segs[i].firstPos, int64(l.ctl.CheckpointRedoPos) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
	if first < 0 || redo <= first {
		return 0, 0, false
	}
	off = segHeaderSize + redo - first
	h, err := l.headerAt(i, off)
	if err != nil || int64(h.pos) != redo || h.storeID != l.ctl.StoreID || h.prevLen == 0 || int64(h.prevLen) > redo-first { //nolint:gosec // G115: compared, not used
		return 0, 0, false
	}
	prevPos = redo - int64(h.prevLen)
	p, err := l.headerAt(i, off-int64(h.prevLen))
	if err != nil || !l.endsAt(&p, prevPos, redo) {
		return 0, 0, false
	}
	return off, prevPos, true
}

// endsAt reports whether h is the header of a frame of this log from position pos to position end.
func (l *Log) endsAt(h *frameHeader, pos, end int64) bool {
	return int64(h.pos) == pos && h.storeID == l.ctl.StoreID && pos+PagedHeaderSize+int64(h.length) == end //nolint:gosec // G115: compared, not used
}

// headerAt reads and checks the frame header at offset off of segment i.
func (l *Log) headerAt(i int, off int64) (frameHeader, error) {
	rc, err := l.openRawAt(i, off)
	if err != nil {
		return frameHeader{}, err
	}
	defer func() { _ = rc.Close() }() // read only
	b := make([]byte, PagedHeaderSize)
	if _, err := io.ReadFull(rc, b); err != nil {
		return frameHeader{}, err
	}
	return parsePagedHeader(b)
}

// openRawAt opens segment i, positioned at offset off or, in a shorter file, at or after its end.
func (l *Log) openRawAt(i int, off int64) (io.ReadCloser, error) {
	rc, err := l.fsys.Open(l.list.segs[i].path)
	if err != nil {
		return nil, err
	}
	if err := skipTo(rc, off); err != nil {
		_ = rc.Close()
		return nil, err
	}
	return rc, nil
}

// skipTo moves r, of which nothing was read, to offset off. It reads what lies before only when r
// cannot seek.
func skipTo(r io.Reader, off int64) error {
	if s, ok := r.(io.Seeker); ok {
		if _, err := s.Seek(off, io.SeekStart); !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
	}
	if _, err := io.CopyN(io.Discard, r, off); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
