package wal

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// secure.go — what an open does before it trusts the end of the log (rmp #4050).
//
// The scan of an open reads the log from the cache of the operating system, and an fsync that
// succeeds says that the dirty pages of the file are on the disk. That does not make the bytes
// read durable. When an fsync fails, Linux marks the pages clean, although they were not written,
// and reports the error once. A process that dies then leaves an end of the log that every later
// process can read and that no later fsync writes. Everything logged behind it would be lost at a
// power failure, acknowledged commits too: a log ends where a frame is missing.
//
// So the bytes that are not PROVED to be durable are written again, which makes their pages dirty,
// and synced, before the writer takes the end as durable and before anything else is written.
//
// # What proves that the log was durable to a position
//
// Every one of these was written from [Writer.DurablePos], which moves only after an fsync of the
// log that succeeded. A failed one ends the writer for good (poison), so also a process whose
// fsync failed never names a position that was not synced before:
//
//   - the durable floor of the control file ([Control].DurableFloor);
//   - the checkpoint stamps of the data files ([Options.DurableHint]);
//   - the durable position in the header of each frame, whose checksum is good;
//   - the start of the last segment that holds a frame, because a segment is used only after the
//     one before it was synced (switchSegment).
//
// The first three are true whether or not they are durable themselves: the statement is about
// the bytes before them. They speak of the files they were written for. In a copy of a store they
// say nothing, so there the whole last segment is written again ([Options.Copied]). Of its frames below
// the redo point only those are checked that every open checks (redostart.go): damage of another one is no
// reason to refuse a copy, as it is none to refuse the original.
//
// What is left is at most one segment, and usually the records of the last group commit. After a
// clean close it is nothing: the control file names the end.

// errEndChanged reports that the end of the log read differently the second time: its pages had
// left the cache, and the disk does not hold what was in them. Nothing was written.
var errEndChanged = errors.New("wal: the end of the log is not on the disk")

// maxSecureScans bounds the scans of one open that end with errEndChanged.
const maxSecureScans = 4

// noteFrame keeps what the frame at position pos, of size bytes, proves and where the part that is
// not proved begins. first says that it is the first frame of its segment.
func (l *Log) noteFrame(pos, size, durable int64, first bool) {
	if first {
		l.unproved = l.unproved[:0]
		l.proved = max(l.proved, pos)
	}
	l.proved = max(l.proved, durable)
	i := 0
	for i < len(l.unproved) && l.unproved[i].end <= l.proved {
		i++
	}
	if i > 0 {
		l.unproved = append(l.unproved[:0], l.unproved[i:]...)
	}
	if pos+size > l.proved {
		l.unproved = append(l.unproved, frameSpan{pos, pos + size})
	}
}

// frameSpan is the range of positions of one frame.
type frameSpan struct{ start, end int64 }

// unprovedFrom returns the position of the first frame that nothing proves to be durable, or the
// end of the log. It is final once [Log.Frames] has run.
func (l *Log) unprovedFrom() int64 {
	proved := max(l.proved, l.hint, int64(l.ctl.DurableFloor)) //nolint:gosec // G115: positions are bounded by int64 file arithmetic
	for _, s := range l.unproved {
		if s.end > proved {
			return s.start
		}
	}
	return l.end
}

// secureEnd writes the frames of the last segment that nothing proves to be durable again, cuts a
// torn tail when cut is set, and syncs the segment. It reports whether it did anything. all
// takes the whole segment for unproved.
//
// The frames are read once more, all of them before the first is written, and checked: between
// the scan and this read a clean page can have left the cache, and the disk then gives what it
// has. Writing that back would make a hole durable under a log taken for whole. errEndChanged
// reports it, and the caller scans again.
//
// A power failure while it writes leaves in every sector the bytes of the log or what the disk
// held before, so it takes nothing away.
func (w *Writer) secureEnd(log *Log, all, cut bool) (bool, error) {
	if log.frames == 0 && !cut {
		return false, nil
	}
	seg := log.list.segs[log.stopSeg]
	// The scan may have stopped at the first frame of a segment: that one is torn, and the
	// segment before it was synced when this one was begun.
	begin := log.end - (log.stopOff - segHeaderSize)
	from := max(log.unprovedFrom(), begin)
	if all {
		from = begin
	}
	if from >= log.end && !cut {
		return false, nil
	}
	var again []byte
	off := log.stopOff - (log.end - from) // log.end is at stopOff of this segment
	if from < log.end {
		var err error
		if again, err = log.readAgain(log.stopSeg, off, from); err != nil {
			return false, err
		}
	}
	f, err := w.fsys.OpenFile(seg.path, os.O_RDWR)
	if err != nil {
		return false, fmt.Errorf("wal: open segment %d: %w", seg.no, err)
	}
	if err := rewrite(f, again, off, log.stopOff, cut); err != nil {
		_ = f.Close()
		return false, fmt.Errorf("wal: make the end of segment %d durable: %w", seg.no, err)
	}
	if err := f.Close(); err != nil {
		return false, fmt.Errorf("wal: close segment %d: %w", seg.no, err)
	}
	if len(again) > 0 { // a cut alone, of the zeros of a log that was in use, writes nothing again
		metrics.IncCounter("store.wal.Open.rewrittenBytes", uint64(len(again)))
	}
	return true, nil
}

// rewrite writes b at offset off of f, cuts f at end when cut is set, and syncs it.
func rewrite(f WALFile, b []byte, off, end int64, cut bool) error {
	if len(b) > 0 {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return err
		}
		if _, err := f.Write(b); err != nil {
			return err
		}
	}
	if cut {
		if err := f.Truncate(end); err != nil {
			return err
		}
	}
	return f.Sync()
}

// readAgain returns the bytes of segment i from offset off, position from, to the end of the log,
// and checks every frame in them, but below the redo point, when the scan began there, only what the scan
// has checked: the first frame of the segment and the header of the frame before the redo point. A hole in
// one of these would make the next open refuse the log.
func (l *Log) readAgain(i int, off, from int64) ([]byte, error) {
	rc, br, err := l.openSegmentAt(i, off)
	if err != nil {
		return nil, fmt.Errorf("wal: read segment %d: %w", l.list.segs[i].no, err)
	}
	defer func() { _ = rc.Close() }()
	b := make([]byte, l.end-from)
	if _, err := io.ReadFull(br, b); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: %w", errEndChanged, err)
		}
		return nil, fmt.Errorf("wal: read segment %d: %w", l.list.segs[i].no, err)
	}
	start := from
	if from < l.skippedTo { // then from is the first frame of the segment
		start = l.skippedTo
		first, err := decodeFrame(bytes.NewReader(b), l.fam, nil)
		if err != nil || int64(first.Pos) != from || first.StoreID != l.ctl.StoreID { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			return nil, fmt.Errorf("%w: the first frame of the segment, at position %d: %v", errEndChanged, from, err) //nolint:errorlint // err may be nil, which %w prints as %!w(<nil>); errEndChanged is the cause
		}
		prev, err := parsePagedHeader(b[l.skippedPrev-from:])
		if err != nil || !l.endsAt(&prev, l.skippedPrev, start) {
			return nil, fmt.Errorf("%w: the frame before the redo point, at position %d: %v", errEndChanged, l.skippedPrev, err) //nolint:errorlint // err may be nil, which %w prints as %!w(<nil>); errEndChanged is the cause
		}
	}
	r := bufio.NewReader(bytes.NewReader(b[start-from:]))
	var buf frameBuf
	for pos := start; pos < l.end; {
		f, err := decodeFrame(r, l.fam, &buf)
		if err != nil {
			return nil, fmt.Errorf("%w: position %d: %w", errEndChanged, pos, err)
		}
		if int64(f.Pos) != pos || f.StoreID != l.ctl.StoreID { //nolint:gosec // G115: positions are bounded by int64 file arithmetic
			return nil, fmt.Errorf("%w: a frame of position %d at %d", errEndChanged, f.Pos, pos)
		}
		pos += int64(FrameSize(f))
	}
	return b, nil
}
