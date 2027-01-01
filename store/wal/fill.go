package wal

import (
	"io"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// fill.go — zeros after the last frame of the active segment (docs/design-log-fill-ahead.md).
//
// A commit that makes the file longer also makes its fsync wait until the file system has recorded
// the new size, which on ext4 and xfs is a second wait of the device. So the goroutine that writes
// the log writes zeros after the last frame, in the round that needs an fsync anyway, and the
// commits after it write over them.
//
// Three rules keep the end of the log readable (storage format §14.8):
//
//   - Only zeros lie after the last frame, in space that never held a frame: a reader takes them
//     for a file that has grown (C1), and a frame that was written over them in part for an
//     unwritten one (C3).
//   - A segment that has a successor ends at its last frame, because zeros in front of a later
//     segment mean that frames are missing (C2). A fill ends at the target size at the latest, and a
//     segment is left at that size or above it, so its frames have passed every zero by then.
//     [pagedLog.switchSegment] cuts all the same before its fsync, in case one of these two
//     rules changes: it costs a comparison.
//   - The zeros follow the write rule of the frames: every write ends at a frame or at a block.

// Sizes of a fill. The step doubles, so the zeros written are at most about the frames written, plus
// the first step.
const (
	fillFirst = 64 << 10
	fillMax   = 1 << 20
	fillChunk = 64 << 10 // the size of one write; a multiple of writeBlock
)

// logFill is the state of the fill, guarded by pagedLog.writeMu.
type logFill struct {
	// end is the file offset at which the zeros end. The active segment holds zeros while it is above
	// the end of the last frame.
	end  int64
	step int64 // size of the next fill
	// off says that a fill of the active segment has failed: it gets no other.
	off   bool
	zeros []byte // what is written; made at the first fill
}

// fillAhead writes zeros after the last frame when the last write has passed those that were there.
// The fsync of the round, which the caller issues next, covers them. An error of the fill is none of the
// log: it gives the space back. Only when the file cannot be brought back does it return an error, which has
// poisoned the writer. The caller holds writeMu.
func (p *pagedLog) fillAhead() error {
	w, f := p.w, &p.fill
	end := w.activeOffset(p.written)
	if p.shut || f.off || end <= f.end {
		return nil
	}
	if f.step == 0 {
		f.step = fillFirst
	}
	if p.written-w.durableAt.Load() >= f.step/4 {
		return nil // a large round pays for its own size
	}
	to := min(end+f.step, w.segSize) &^ (writeBlock - 1)
	if to <= end {
		return nil // the segment is about full
	}
	err := p.writeZeros(end, to)
	if err != nil {
		metrics.IncCounter("store.wal.fill.errors", 1)
		f.off = true
		if err := w.f.Truncate(end); err != nil {
			return p.poison(err)
		}
	}
	// The next frame goes over the zeros.
	if _, err := w.f.Seek(end, io.SeekStart); err != nil {
		return p.poison(err)
	}
	if err == nil {
		f.end, f.step = to, min(2*f.step, fillMax)
	}
	return nil
}

// writeZeros writes zeros from offset off, where the file is positioned, to offset to.
func (p *pagedLog) writeZeros(off, to int64) error {
	if p.fill.zeros == nil {
		p.fill.zeros = make([]byte, fillChunk)
	}
	for off < to {
		n := min(fillChunk-off%writeBlock, to-off)
		if err := p.writeAll(p.fill.zeros[:n]); err != nil {
			return err
		}
		off += n
	}
	return nil
}

// cutFill ends the active segment at its last frame. The caller holds writeMu.
func (p *pagedLog) cutFill() error {
	end := p.w.activeOffset(p.written)
	if p.fill.end <= end {
		return nil
	}
	if err := p.w.f.Truncate(end); err != nil {
		return err
	}
	p.fill.end = end
	return nil
}
