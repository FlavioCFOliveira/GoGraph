package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ErrNotRepairable is wrapped by the error of a [Repair] whose action does not fit the
// damage. Restore a backup.
var ErrNotRepairable = errors.New("check: this damage cannot be repaired")

// ErrTarget reports a destination that is not absent or an empty directory, or that lies
// inside the damaged store.
var ErrTarget = claimdir.ErrTarget

// RepairOptions names what [Repair] does. One action must be set.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type RepairOptions struct {
	// CutLog ends the write-ahead log of the copy where its intact part ends. It loses
	// every commit after that place, and says which.
	CutLog bool
}

// LostCommit is a transaction that a repair dropped.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type LostCommit struct {
	// Pos is the position of its COMMIT record in the log.
	Pos int64
	// TxID and CommitTS identify it.
	TxID, CommitTS uint64
	// Acknowledged tells that the store had reported it as committed for certain. Another
	// one may have been acknowledged too.
	Acknowledged bool
}

// RepairReport is what [Repair] did.
//
// Concurrency: read-only once returned, and safe for concurrent use.
type RepairReport struct {
	// End is the position at which the log now ends, DurableTo the highest one it is
	// proved to have been durable to, and Reason what was wrong there.
	End, DurableTo int64
	Reason         string
	// DamagedAt is the position of the record that is damaged and with which the cut
	// begins, or -1 when nothing follows End although the log went on. Nobody can say what
	// the record was. It may have been an acknowledged commit.
	DamagedAt int64
	// DroppedFrames and UnreadableFrames count the records from End on, and those of them
	// that are damaged, the one at DamagedAt included. Damage can also hide records
	// entirely.
	DroppedFrames, UnreadableFrames int
	// Lost are the commits among them. Truncated tells that there are more.
	Lost      []LostCommit
	Truncated bool
	// Verify is the check of the repaired copy.
	Verify *VerifyReport
}

func (r *RepairReport) String() string {
	var b strings.Builder
	b.WriteString("THE COPY IS REPAIRED BY LEAVING RECORDS OUT. ACKNOWLEDGED COMMITS MAY BE LOST.\n")
	fmt.Fprintf(&b, "the log was cut at position %d: %s\n", r.End, r.Reason)
	fmt.Fprintf(&b, "it is proved to have been durable to position %d\n", r.DurableTo)
	fmt.Fprintf(&b, "%d records were found after the cut, %d of them damaged\n", r.DroppedFrames, r.UnreadableFrames)
	if r.DamagedAt >= 0 {
		fmt.Fprintf(&b, "the record at position %d is damaged and left out: it may have been a commit that was acknowledged\n", r.DamagedAt)
	}
	for _, c := range r.Lost {
		state := "may have been acknowledged"
		if c.Acknowledged {
			state = "WAS ACKNOWLEDGED AND IS LOST"
		}
		fmt.Fprintf(&b, "commit at position %d, transaction %#x, timestamp %d: %s\n", c.Pos, c.TxID, c.CommitTS, state)
	}
	if r.Truncated {
		b.WriteString("there are more records after the cut than this report holds\n")
	}
	if r.DurableTo > r.End {
		fmt.Fprintf(&b, "every commit between positions %d and %d was acknowledged and is lost, also one that this report could not read\n", r.End, r.DurableTo)
	}
	return b.String()
}

// Repair writes a repaired copy of the store in src into dst, which must be absent or
// empty and outside src, and whose parent must exist, and verifies the copy. Both may be
// symbolic links to the directory. The copy
// always lacks something that had been written, and so perhaps acknowledged: the report
// says what is known about it. Repair never changes src, and never runs by itself: an open only
// refuses a damaged store. No process may have src open.
//
// With CutLog it needs a log that is damaged after its last checkpoint: the intact part
// reaches the end of the CHECKPOINT record, and no data file holds a change from after the
// cut. Else it fails with an error that wraps [ErrNotRepairable], says which condition
// fails, and creates nothing; the way back is then a backup.
func Repair(ctx context.Context, src, dst string, o RepairOptions) (*RepairReport, error) {
	if !o.CutLog {
		return nil, errors.New("check: repair: no action given")
	}
	unlock, err := lockForReading(src)
	if err != nil {
		return nil, fmt.Errorf("check: repair %q: %w", src, err)
	}
	defer unlock()
	d, err := cuttable(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("check: repair %q: %w", src, err)
	}
	target, err := claimdir.Claim(pagefile.NewOSFS(nil), dst, paged.WALFileName, src, true)
	if err != nil {
		return nil, fmt.Errorf("check: repair %q into %q: %w", src, dst, err)
	}
	defer target.Release()
	dst = target.Path()
	rep := &RepairReport{End: d.End, DurableTo: d.DurableTo, Reason: d.Error(), DamagedAt: -1, DroppedFrames: len(d.Dropped), Truncated: d.Truncated}
	for _, f := range d.Dropped {
		if !f.Readable {
			rep.UnreadableFrames++
		}
		if f.AtCut {
			rep.DamagedAt = f.Pos
		}
		if f.Commit {
			rep.Lost = append(rep.Lost, LostCommit{Pos: f.Pos, TxID: f.TxID, CommitTS: f.CommitTS, Acknowledged: f.End <= d.DurableTo})
		}
	}
	if err = cutCopy(ctx, src, dst, d); err == nil {
		rep.Verify, err = verify(ctx, dst, VerifyOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("check: repair %q into %q: %w", src, dst, errors.Join(err, target.Discard()))
	}
	target.Finish()
	return rep, nil
}

// cuttable returns the damage of the log of the store in dir, when cutting it there gives
// a store that is right up to that place.
func cuttable(ctx context.Context, dir string) (*wal.Damage, error) {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w by cutting the log: %w; restore a backup", ErrNotRepairable, fmt.Errorf(format, args...))
	}
	walPath := filepath.Join(dir, paged.WALFileName)
	lg, err := wal.OpenLogCtx(ctx, walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		return nil, refuse("%w", err)
	}
	defer func() { _ = lg.Close() }() // read only
	for range lg.Frames() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err // the end of the log is not known
	}
	d, err := lg.Damage()
	switch {
	case err != nil:
		return nil, err
	case d == nil && lg.TailError() == nil:
		return nil, refuse("the log is not damaged")
	case d == nil:
		return nil, refuse("%w", lg.TailError())
	}
	ctl, _ := lg.Control()
	end := uint64(d.End) //nolint:gosec // G115: a log position
	if ctl.DurableFloor > end {
		return nil, refuse("the damage at position %d lies before the end of the last checkpoint, %d", d.End, ctl.DurableFloor)
	}
	files, err := pagefile.OpenAll(dir, pagefile.OpenOptions{IOMode: pagefile.Buffered, StoreID: ctl.StoreID})
	if err != nil {
		return nil, refuse("%w", err)
	}
	defer func() { _ = files.Close() }() // read only
	proved, by, err := files.CheckStamps(ctl.Lineage, ctl.CheckpointSeq, ctl.CheckpointRedoPos)
	if err != nil {
		return nil, refuse("%w", err)
	}
	if proved > end {
		return nil, refuse("a checkpoint after position %d has written %s", d.End, by)
	}
	if _, err := files.ScanCopy(ctx, end, nil); err != nil {
		if errors.Is(err, pagefile.ErrCorrupt) {
			return nil, refuse("%w", err)
		}
		return nil, err
	}
	return d, nil
}

// cutCopy copies the store in src into dst with the log cut as d says. The control file is
// written last; it is the one of src, so the first open of dst knows that it is a copy and
// checks every page again. The caller has claimed dst.
func cutCopy(ctx context.Context, src, dst string, d *wal.Damage) error {
	for _, dir := range []string{filepath.Join(dst, pagefile.PagesDir), wal.SegmentDir(filepath.Join(dst, paged.WALFileName))} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	for _, k := range pagefile.FileKinds() {
		rel := filepath.Join(pagefile.PagesDir, k.String())
		if err := copyFile(ctx, filepath.Join(src, rel), filepath.Join(dst, rel), -1); err != nil {
			return err
		}
	}
	from, to := filepath.Join(src, paged.WALFileName), filepath.Join(dst, paged.WALFileName)
	segs, err := pagefile.NewOSFS(nil).ReadDir(wal.SegmentDir(from))
	if err != nil {
		return err
	}
	last := filepath.Base(wal.SegmentPath(from, d.Segment))
	for _, s := range segs { // sorted, and the names sort as the numbers do
		if s > last {
			break
		}
		n := int64(-1)
		if s == last {
			n = d.Offset
		}
		if err := copyFile(ctx, filepath.Join(wal.SegmentDir(from), s), filepath.Join(wal.SegmentDir(to), s), n); err != nil {
			return err
		}
	}
	osfs := pagefile.NewOSFS(nil)
	if err := errors.Join(osfs.SyncDir(filepath.Join(dst, pagefile.PagesDir)), osfs.SyncDir(wal.SegmentDir(to))); err != nil {
		return err
	}
	// Under its name only once it is whole: a copy cut here has no control file and its mark.
	tmp := wal.ControlPath(to) + ".tmp"
	if err := copyFile(ctx, wal.ControlPath(from), tmp, -1); err != nil {
		return err
	}
	if err := os.Rename(tmp, wal.ControlPath(to)); err != nil {
		return err
	}
	return errors.Join(osfs.SyncDir(dst), osfs.SyncDir(filepath.Dir(filepath.Clean(dst))))
}

// copyFile copies the first n bytes of src, or all of it when n is negative, into the new
// file dst, durably. It leaves out blocks of zeros, which then read as zeros.
func copyFile(ctx context.Context, src, dst string, n int64) (err error) {
	in, err := storefile.OpenFile(src, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }() // read only
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if n < 0 {
		n = fi.Size()
	}
	out, err := storefile.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	if err := out.Truncate(n); err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	zero := make([]byte, len(buf))
	for off := int64(0); off < n; {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := buf[:min(n-off, int64(len(buf)))]
		if _, err := io.ReadFull(in, b); err != nil {
			return err
		}
		if !bytes.Equal(b, zero[:len(b)]) {
			if _, err := out.WriteAt(b, off); err != nil {
				return err
			}
		}
		off += int64(len(b))
	}
	return out.Sync()
}
