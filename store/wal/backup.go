package wal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrHeld is returned by [Writer.Hold] when a hold is in place.
var ErrHeld = errors.New("wal: the segments are held already")

// NewID draws a random number that is not 0, as store ids and lineages are.
func NewID() (uint64, error) { return newStoreID() }

// Hold keeps every segment from the one that holds position pos on, whatever checkpoints
// say, until Release. A backup holds the log it still has to copy. There is one hold; it
// is in memory only. Moving it forward with [Writer.MoveHold] lets segments go.
func (w *Writer) Hold(pos int64) error {
	w.segMu.Lock()
	defer w.segMu.Unlock()
	if w.held {
		return ErrHeld
	}
	w.held, w.holdPos = true, pos
	return nil
}

// MoveHold moves the hold forward to pos.
func (w *Writer) MoveHold(pos int64) {
	w.segMu.Lock()
	defer w.segMu.Unlock()
	w.holdPos = max(w.holdPos, pos)
}

// Release ends the hold; the next checkpoint removes what it kept.
func (w *Writer) Release() {
	w.segMu.Lock()
	defer w.segMu.Unlock()
	w.held = false
}

// CopyTo writes a log of its own at walPath, on the filesystem of w, that holds what w
// holds from the redo point of ctl to end. The caller holds the segments from that redo
// point on ([Writer.Hold]), and w is durable to end, a position at which a frame ends.
//
// ctl is a control file of w. The new one is written last, with lineage and end as the
// position the log was durable to, so a directory without it is no store. before is
// called ahead of it, once the segments are durable. wait, when not nil, is called with
// the bytes of each piece before it is copied.
func (w *Writer) CopyTo(ctx context.Context, walPath string, ctl Control, lineage uint64, end int64, wait func(n int64) error, before func() error) error { //nolint:gocritic // hugeParam: once per backup
	redo := int64(ctl.CheckpointRedoPos) //nolint:gosec // G115: positions are bounded
	if end < redo || end > w.DurablePos() {
		return fmt.Errorf("wal: copy to position %d: not in [%d, %d]", end, redo, w.DurablePos())
	}
	w.segMu.Lock()
	segs := append([]segMeta(nil), w.segs...)
	w.segMu.Unlock()
	for len(segs) > 1 && segs[1].start <= redo {
		segs = segs[1:]
	}
	if len(segs) == 0 || segs[0].start > redo {
		return fmt.Errorf("wal: copy from position %d: %w", redo, ErrSegmentGap)
	}
	if err := w.fsys.MkdirAll(SegmentDir(walPath)); err != nil {
		return fmt.Errorf("wal: create segment directory: %w", err)
	}
	for i, s := range segs {
		if i > 0 && s.start >= end {
			break
		}
		stop := end
		if i+1 < len(segs) {
			stop = min(stop, segs[i+1].start)
		}
		if err := w.copySegment(ctx, SegmentPath(w.path, s.no), SegmentPath(walPath, s.no), segHeaderSize+stop-s.start, wait); err != nil {
			return err
		}
	}
	if err := w.dirFsync(SegmentPath(walPath, segs[0].no)); err != nil {
		return fmt.Errorf("wal: fsync segment directory: %w", err)
	}
	if err := w.dirFsync(SegmentDir(walPath)); err != nil {
		return fmt.Errorf("wal: fsync parent of segment directory: %w", err)
	}
	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}
	ctl.Lineage, ctl.DurableFloor = lineage, uint64(end)                                                     //nolint:gosec // G115: positions are non-negative
	ctl.OldestRetainedPos, ctl.PrevFramePosAtOR = uint64(segs[0].start), framePosToCtl(segs[0].prevFramePos) //nolint:gosec // G115: positions are non-negative
	return w.publishControlAt(walPath, &ctl, "backup.control-tmp-pre-rename", "backup.control-renamed-pre-dirfsync")
}

// copySegment copies the first n bytes of the segment at src into a new file dst.
func (w *Writer) copySegment(ctx context.Context, src, dst string, n int64, wait func(int64) error) (err error) {
	in, err := w.fsys.OpenFile(src, os.O_RDONLY)
	if err != nil {
		return fmt.Errorf("wal: copy segment: %w", err)
	}
	defer func() { _ = in.Close() }() // read only
	out, err := w.fsys.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return fmt.Errorf("wal: copy segment: %w", err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("wal: close %q: %w", dst, cerr)
		}
	}()
	buf := make([]byte, 256<<10)
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := buf[:min(n, int64(len(buf)))]
		if wait != nil {
			if err := wait(int64(len(b))); err != nil {
				return err
			}
		}
		if _, err := io.ReadFull(in, b); err != nil {
			return fmt.Errorf("wal: read %q: %w", src, err)
		}
		if _, err := out.Write(b); err != nil {
			return fmt.Errorf("wal: write %q: %w", dst, err)
		}
		n -= int64(len(b))
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("wal: fsync %q: %w", dst, err)
	}
	return nil
}
