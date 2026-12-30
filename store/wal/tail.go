package wal

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// The end of a [PagedVersion] log (storage format §14.8). V is the end of its longest
// valid prefix. What follows V is one of three things: nothing, bytes that no fsync
// covered when the process or the machine stopped, or damage of bytes that were durable.
// Only the last one loses commits that were acknowledged, and it must never be taken for
// one of the others.
//
// A witness proves that the log was durable beyond V: the control file (W1), a later
// frame of the same segment (W2), a later segment (W3), or a checkpoint stamp of a data
// file (W4). Without a witness a damaged frame is an unsynced one only when a part of it
// was never written: the writer ends every write at a frame or at a block of
// [writeBlock] bytes, so each sector of the file holds all bytes of a frame or none, and
// no sector holds only zeros of a frame (mask.go). A frame with all its sectors and a
// wrong checksum was changed after it was written.

// The rules of the end of the log.
const (
	RuleProved  = "C2" // a witness proves that the log went on
	RuleChanged = "C5" // a frame that was written whole does not verify
)

// sectorSize is the unit in which a device writes: whole or not at all.
const sectorSize = 512

// LogDamageError reports that durable bytes of the log are damaged or missing: commits
// that were acknowledged may be lost, so the store is not opened. It satisfies
// errors.Is(err, [pagefile.ErrCorrupt]), never errors.Is(err, [ErrTornFrame]), and wraps
// any other error of the frame. It is read-only once returned.
//
// Concurrency: read-only once returned, and safe for concurrent use.
type LogDamageError struct {
	// End is V, the position at which the intact part of the log ends.
	End int64
	// Rule is [RuleProved] or [RuleChanged].
	Rule string
	// Witness says what proves the damage.
	Witness string
	// DurableTo is the highest position the log is proved to have been durable to; End
	// when there is no such proof.
	DurableTo int64
	// Cause is why the frame at End does not verify; nil when no frame follows.
	Cause error
}

func (e *LogDamageError) Error() string {
	s := fmt.Sprintf("wal: the log is damaged at position %d (rule %s): %s", e.End, e.Rule, e.Witness)
	if e.DurableTo > e.End {
		s += fmt.Sprintf("; it was durable to position %d", e.DurableTo)
	}
	if e.Cause != nil {
		s += ": " + e.Cause.Error()
	}
	return s + "; nothing was changed, see gograph-check"
}

// Is reports whether target is [pagefile.ErrCorrupt].
func (e *LogDamageError) Is(target error) bool { return target == pagefile.ErrCorrupt }

// Unwrap returns the cause, except a torn frame: [ErrTornFrame] stands for a harmless end
// of the log, which this is not, and callers cut the log there.
func (e *LogDamageError) Unwrap() error {
	if errors.Is(e.Cause, ErrTornFrame) {
		return nil
	}
	return e.Cause
}

// DiscardedRange is the unsynced end of the log that an open cut off (rule C3).
//
// Concurrency: read-only once returned, and safe for concurrent use.
type DiscardedRange struct {
	// From and To bound it: To is the position the file reached.
	From, To int64
	// Frames and Commits count what was still readable in it: whole frames, and those
	// that hold a COMMIT record. After a power failure or the death of a process none of
	// them was acknowledged, nor was the frame at From. A medium that lost a sector of the
	// last records gives the same picture, and those may have been acknowledged.
	Frames, Commits int
}

// tailScan is what follows the intact part of the log in its segment.
type tailScan struct {
	size      int64 // bytes from V to the end of the file
	zeros     bool  // all of them are zero
	unwritten bool  // a sector of the damaged frame was never written
	// durable is the highest durable position in the header of a later frame, and at
	// that frame's position; 0 for none.
	durable, at int64
	first       bool    // a frame at V itself counts too
	frames      []int64 // offsets after V of later frames with an intact header
}

// maxTailFrames bounds the frames that a [DiscardedRange] counts.
const maxTailFrames = 1 << 16

// classifyTail decides what follows position v, at offset off of segment i, where the
// scan stopped with cause; nil at the end of the segment. It returns the error the log
// ends with: nil for a clean end, [ErrTornFrame] for a tail to cut, else damage.
func (l *Log) classifyTail(i int, off, v int64, cause error) error {
	l.stopSeg, l.stopOff = i, off
	if errors.Is(cause, pagefile.ErrFormat) {
		return cause
	}
	var t tailScan
	t.zeros = true
	if cause != nil {
		if err := l.scanTail(i, off, v, &t); err != nil {
			return fmt.Errorf("wal: read the end of segment %d: %w", l.list.segs[i].no, err)
		}
	}
	damage := &LogDamageError{End: v, Rule: RuleProved, DurableTo: v, Cause: cause}
	proof := func(to int64, witness string) {
		if to > damage.DurableTo || damage.Witness == "" {
			damage.DurableTo, damage.Witness = max(to, damage.DurableTo), witness
		}
	}
	if floor := int64(l.ctl.DurableFloor); floor > v { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
		proof(floor, fmt.Sprintf("the control file says that the log was durable to position %d", floor))
	}
	if l.hint > v {
		proof(l.hint, fmt.Sprintf("%s says that the log was durable to position %d", l.hintBy, l.hint))
	}
	if t.durable > v {
		proof(t.durable, fmt.Sprintf("the frame at position %d says that the log was durable to position %d", t.at, t.durable))
	}
	for j := i + 1; j < len(l.list.segs); j++ {
		used, err := l.segmentUsed(j)
		if err != nil {
			return err
		}
		if used {
			proof(v, fmt.Sprintf("segment %d was written, and every segment before it was durable then", l.list.segs[j].no))
			break
		}
	}
	switch {
	case damage.Witness != "":
		return damage
	case cause == nil:
		return nil
	case t.zeros:
		// The file had grown, and nothing was written: nothing is lost with it.
		return fmt.Errorf("%w: %d zero bytes", ErrTornFrame, t.size)
	case t.unwritten:
		l.discarded = &DiscardedRange{From: v, To: v + t.size}
		if err := l.countDiscarded(i, off, t.frames); err != nil {
			return err
		}
		return fmt.Errorf("%w: %w", ErrTornFrame, cause)
	}
	damage.Rule = RuleChanged
	damage.Witness = "every sector of the frame was written, so it was changed afterwards"
	return damage
}

// openSegmentAt opens segment i for reading from offset off.
func (l *Log) openSegmentAt(i int, off int64) (io.ReadCloser, *bufio.Reader, error) {
	rc, err := l.fsys.Open(l.list.segs[i].path)
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(rc, 256<<10)
	if _, err := io.CopyN(io.Discard, br, off); err != nil && !errors.Is(err, io.EOF) {
		_ = rc.Close()
		return nil, nil, err
	}
	return rc, br, nil
}

// segmentUsed reports whether segment i holds a non-zero byte after its header.
func (l *Log) segmentUsed(i int) (bool, error) {
	rc, br, err := l.openSegmentAt(i, segHeaderSize)
	if err != nil {
		return false, fmt.Errorf("wal: read segment %d: %w", l.list.segs[i].no, err)
	}
	defer func() { _ = rc.Close() }()
	buf := make([]byte, 64<<10)
	for {
		n, err := io.ReadFull(br, buf)
		if !allZero(buf[:n]) {
			return true, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("wal: read segment %d: %w", l.list.segs[i].no, err)
		}
	}
}

// scanTail reads segment i from offset off, the position v, to its end, and fills t.
//
// It looks for later frames at every byte. A header counts only when it names the
// position that its offset implies, so that a copy of a log inside a value of the user
// proves nothing.
func (l *Log) scanTail(i int, off, v int64, t *tailScan) error {
	rc, br, err := l.openSegmentAt(i, off)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	// The sectors that the damaged frame should fill: those of its header, and of its
	// payload when the header can be trusted.
	head, err := br.Peek(PagedHeaderSize)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	frameEnd := off + PagedHeaderSize
	if len(head) == PagedHeaderSize {
		if h, err := parsePagedHeader(head); err == nil {
			frameEnd += int64(h.length)
		}
	}
	const chunk = 1 << 20 // a multiple of the sector size
	buf := make([]byte, 0, chunk+PagedHeaderSize)
	bufOff := off // file offset of buf[0]
	next := off   // file offset of the next byte to read
	for {
		// Read up to a sector boundary, so that every piece below is a whole sector, or
		// the first or the last one.
		want := chunk - int(next%sectorSize)
		at := len(buf)
		buf = buf[:at+want]
		n, rerr := io.ReadFull(br, buf[at:])
		buf = buf[:at+n]
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return rerr
		}
		for p := at; p < len(buf); {
			start := bufOff + int64(p)
			q := min(len(buf), p+sectorSize-int(start%sectorSize))
			if !allZero(buf[p:q]) {
				t.zeros = false
			} else if start < frameEnd {
				t.unwritten = true
			}
			p = q
		}
		next += int64(n)
		for p := 0; p+PagedHeaderSize <= len(buf); p++ {
			m := bytes.Index(buf[p:len(buf)-PagedHeaderSize+len(Magic)], Magic[:])
			if m < 0 {
				break
			}
			p += m
			pos := v + bufOff + int64(p) - off
			h, err := parsePagedHeader(buf[p:])
			if err != nil || h.storeID != l.ctl.StoreID || int64(h.pos) != pos || pos == v && !t.first { //nolint:gosec // G115: compared, not used
				continue
			}
			if d := int64(h.durablePos); d > t.durable && d <= pos { //nolint:gosec // G115: bounded by pos
				t.durable, t.at = d, pos
			}
			if len(t.frames) < maxTailFrames {
				t.frames = append(t.frames, pos-v)
			}
		}
		if rerr != nil {
			break
		}
		keep := min(len(buf), PagedHeaderSize-1)
		bufOff += int64(len(buf) - keep)
		buf = buf[:copy(buf, buf[len(buf)-keep:])]
	}
	t.size = next - off
	if off+t.size < frameEnd {
		t.unwritten = true // the frame leaves the file
	}
	return nil
}

// countDiscarded counts in l.discarded the frames that are still whole: frames holds the
// offsets after V, at offset off of segment i, of the intact headers.
func (l *Log) countDiscarded(i int, off int64, frames []int64) error {
	if len(frames) == 0 {
		return nil
	}
	rc, br, err := l.openSegmentAt(i, off)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	at := int64(0)
	for _, f := range frames {
		if f < at {
			continue // inside the payload of the frame before
		}
		if _, err := io.CopyN(io.Discard, br, f-at); err != nil {
			return nil // the frame before ended the file
		}
		fr, err := decodePagedFrame(br)
		if err != nil {
			// The payload is damaged; its length is known, but not worth a seek here.
			return nil
		}
		at = f + int64(FrameSize(fr))
		l.discarded.Frames++
		if rv, err := DecodeRecord(fr.Payload); err == nil && rv.Type() == RecCommit {
			l.discarded.Commits++
		}
	}
	return nil
}

// DroppedFrame is a frame of a log after the place where it is damaged.
//
// Concurrency: read-only once returned, and safe for concurrent use.
type DroppedFrame struct {
	// Pos is its position, and End that of its end; 0 when it cannot be read.
	Pos, End int64
	// AtCut marks the damaged frame at which the intact part ends.
	AtCut bool
	// Readable tells that its content is intact. Commit tells that it then holds a
	// COMMIT record, of transaction TxID with timestamp CommitTS.
	Readable, Commit bool
	TxID, CommitTS   uint64
}

// Damage describes a damaged log for a repair that cuts it.
//
// Concurrency: read-only once returned, and safe for concurrent use.
type Damage struct {
	*LogDamageError
	// Segment and Offset are where the intact part ends in the files, and LastSegment is
	// the last one that exists.
	Segment, LastSegment uint64
	Offset               int64
	// Dropped are the frames after it that can still be found, in order. Truncated tells
	// that there are more.
	Dropped   []DroppedFrame
	Truncated bool
}

// Damage reads the rest of a log whose [Log.TailError] is a [*LogDamageError]; it returns
// nil for any other log, and for one without a segment, which has no place to cut.
// [Log.Frames] has run.
func (l *Log) Damage() (*Damage, error) {
	var e *LogDamageError
	segs := l.list.segs
	if !errors.As(l.tailErr, &e) || len(segs) == 0 {
		return nil, nil
	}
	d := &Damage{LogDamageError: e, Segment: segs[l.stopSeg].no, LastSegment: segs[len(segs)-1].no, Offset: l.stopOff}
	if e.Cause != nil {
		// Something was written here, and nobody can say what: a COMMIT, perhaps.
		d.Dropped = append(d.Dropped, DroppedFrame{Pos: e.End, AtCut: true})
	}
	for i := l.stopSeg; i < len(segs); i++ {
		off, pos := l.stopOff, e.End
		t := tailScan{zeros: true}
		if i > l.stopSeg {
			if segs[i].firstPos < 0 {
				continue // empty, or its first frame is damaged: its position is unknown
			}
			off, pos, t.first = segHeaderSize, segs[i].firstPos, true
		}
		if err := l.scanTail(i, off, pos, &t); err != nil {
			return nil, fmt.Errorf("wal: read segment %d: %w", segs[i].no, err)
		}
		if err := l.readDropped(i, off, pos, t.frames, d); err != nil {
			return nil, err
		}
		if len(t.frames) == maxTailFrames || len(d.Dropped) >= maxTailFrames {
			d.Truncated = true
			break
		}
	}
	return d, nil
}

// readDropped appends to d the frames of segment i whose headers lie at the given offsets
// after off, which is position pos.
func (l *Log) readDropped(i int, off, pos int64, frames []int64, d *Damage) error {
	end := int64(0)
	for _, f := range frames {
		if f < end {
			continue // inside the payload of the frame before
		}
		rc, br, err := l.openSegmentAt(i, off+f)
		if err != nil {
			return fmt.Errorf("wal: read segment %d: %w", l.list.segs[i].no, err)
		}
		fr, err := decodePagedFrame(br)
		_ = rc.Close() // read only
		df := DroppedFrame{Pos: pos + f, Readable: err == nil}
		if err == nil {
			end = f + int64(FrameSize(fr))
			df.End = pos + end
			if rv, err := DecodeRecord(fr.Payload); err == nil && rv.Type() == RecCommit {
				if cv, err := DecodeCommitMain(rv.Main()); err == nil {
					df.Commit, df.TxID, df.CommitTS = true, rv.TxID(), cv.CommitTS()
				}
			}
		}
		d.Dropped = append(d.Dropped, df)
	}
	return nil
}

// Discarded returns the unsynced range after the end of the log, once [Log.Frames] has
// run and [Log.TailError] is [ErrTornFrame]; nil when there is none, or when it held
// zeros only.
func (l *Log) Discarded() *DiscardedRange { return l.discarded }
