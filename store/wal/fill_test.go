package wal_test

// Tests of the zeros that a paged writer keeps after the last frame (fill.go,
// docs/design-log-fill-ahead.md). Layer: short.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const fillHeader = 32 // of a segment

func fillSegment(no uint64) string { return wal.SegmentPath(tailDir+"/wal", no) }

// addSynced logs record n of size bytes and makes it durable. It returns the end of the log.
func addSynced(w *wal.Writer, n uint64, size int) (int64, error) {
	lsn, err := logRecord(w, payload(n, size))
	if err == nil {
		err = w.SyncGroup(lsn)
	}
	return lsn, err
}

func mustAdd(t *testing.T, w *wal.Writer, n uint64, size int) int64 {
	t.Helper()
	lsn, err := addSynced(w, n, size)
	if err != nil {
		t.Fatalf("record %d: %v", n, err)
	}
	return lsn
}

func openTail(t *testing.T, fs faultfs.WALBackend) *wal.Writer {
	t.Helper()
	w, err := wal.OpenFSWithOptions(fs, tailDir+"/wal", tailOpts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return w
}

func segmentSize(t *testing.T, d *simdisk.Disk, no uint64) int64 {
	t.Helper()
	fi, err := d.Stat(fillSegment(no))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// requireRecords checks that the log holds the records 1 to n and ends cleanly.
func requireRecords(t *testing.T, d *simdisk.Disk, n int) []wal.Frame {
	t.Helper()
	frames, lg, err := readLog(d)
	if err != nil || lg.Discarded() != nil || len(frames) != n {
		t.Fatalf("the log holds %d records and ends with %v (%+v), want %d and a clean end", len(frames), err, lg.Discarded(), n)
	}
	for i, f := range frames {
		if got := binary.LittleEndian.Uint64(f.Payload); got != uint64(i+1) || !bytes.Equal(f.Payload, payload(got, len(f.Payload)-8)) {
			t.Fatalf("record %d of the log is number %d, or has other content", i+1, got)
		}
	}
	return frames
}

// TestCommitsKeepTheSizeOfTheLog: 1,000 small synced commits change the size of the segment at most ten
// times, as an fsync sees it. A closed log ends at its last frame. Without the fill each commit
// changes the size.
func TestCommitsKeepTheSizeOfTheLog(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	size, changes, syncs := int64(0), 0, 0
	c.FailOnSerial(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindSync && op.Path == fillSegment(1) {
			syncs++
			if now := segmentSize(t, d, 1); now != size {
				size = now
				changes++
			}
		}
		return nil
	})
	w := openTail(t, c.WALFS(d.WALFS()))
	changes, syncs = 0, 0
	const commits = 1000
	var end int64
	for n := uint64(1); n <= commits; n++ {
		end = mustAdd(t, w, n, 100)
	}
	if syncs != commits || changes < 1 || changes > 10 {
		t.Errorf("%d fsyncs for %d commits saw the size of the segment change %d times, want 1 to 10", syncs, commits, changes)
	}
	if extra := segmentSize(t, d, 1) - fillHeader - end; extra < 0 || extra > 1<<20 {
		t.Errorf("the segment is %d bytes longer than its frames, want at most 1 MiB", extra)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if n := segmentSize(t, d, 1); n != fillHeader+end {
		t.Errorf("the closed segment has %d bytes, its last frame ends at %d", n, fillHeader+end)
	}
	requireRecords(t, d, commits)
}

// TestLargeRoundsDoNotFill: a round that writes much pays for its own size.
func TestLargeRoundsDoNotFill(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	w := openTail(t, d.WALFS())
	defer func() { _ = w.Close() }()
	for n := uint64(1); n <= 4; n++ {
		if end := mustAdd(t, w, n, 100<<10); segmentSize(t, d, 1) != fillHeader+end {
			t.Fatalf("record %d of 100 KiB: the segment has %d bytes, its last frame ends at %d", n, segmentSize(t, d, 1), fillHeader+end)
		}
	}
}

// TestEndOfFilledLog: each state that the bytes after the last intact frame can have in a segment with
// zeros after it (storage format §14.8, C1, C2, C3, C5).
func TestEndOfFilledLog(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	w := openTail(t, d.WALFS())
	const records = 12
	for n := uint64(1); n <= records; n++ {
		mustAdd(t, w, n, 2000)
	}
	filled, err := d.ReadFile(fillSegment(1))
	if err != nil {
		t.Fatal(err)
	}
	d.CrashProcess()
	_ = w.Close() // the dead process
	frames := requireRecords(t, d, records)
	at := func(i int) int { return fillHeader + int(frames[i].Pos) }
	last := records - 1
	end := at(last) + wal.PagedHeaderSize + len(frames[last].Payload)
	if len(filled) < end+4096 || !bytes.Equal(filled[end:], make([]byte, len(filled)-end)) {
		t.Fatalf("%d bytes in the segment, the last frame ends at %d: there is no fill", len(filled), end)
	}
	edit := func(fn func(b []byte)) []byte {
		b := bytes.Clone(filled)
		fn(b)
		return b
	}
	sector := (at(last)/512 + 2) * 512 // inside the last frame, after its header
	for _, tc := range []struct {
		name string
		b    []byte
		left int    // records that an open keeps
		rule string // of the damage; else the log opens
		cut  bool   // the open reports a discarded tail
	}{
		{name: "nothing", b: filled[:end], left: records},
		{name: "zeros", b: filled, left: records},
		{name: "frame never written", b: edit(func(b []byte) { clear(b[at(last):end]) }), left: records - 1},
		{name: "frame without one sector", b: edit(func(b []byte) { clear(b[sector : sector+512]) }), left: records - 1, cut: true},
		{name: "frame without its first sector", b: edit(func(b []byte) { clear(b[at(last) : (at(last)/512+1)*512]) }), left: records - 1, cut: true},
		{name: "frame changed afterwards", b: edit(func(b []byte) { b[end-1] ^= 1 }), rule: wal.RuleChanged},
		{name: "hole before later frames", b: edit(func(b []byte) { clear(b[at(5):at(6)]) }), rule: wal.RuleProved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putSegment(t, d, tc.b)
			w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
			if tc.rule != "" {
				var damage *wal.LogDamageError
				if !errors.As(err, &damage) || damage.Rule != tc.rule {
					t.Fatalf("open: %v, want damage by rule %s", err, tc.rule)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (w.Discarded() != nil) != tc.cut || (w.DiscardedTail() != nil) != tc.cut {
				t.Errorf("the open reports %+v, %v as cut off, want a report: %t", w.Discarded(), w.DiscardedTail(), tc.cut)
			}
			mustAdd(t, w, uint64(tc.left+1), 10)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			requireRecords(t, d, tc.left+1)
		})
	}
}

// TestCloseLosesOnlyTheCut: the power fails right after a close, whose cut no fsync follows. The zeros are
// back, and the next open finds a clean end.
func TestCloseLosesOnlyTheCut(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	w := openTail(t, d.WALFS())
	end := int64(0)
	for n := uint64(1); n <= 3; n++ {
		end = mustAdd(t, w, n, 100)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	d.CrashHost()
	if segmentSize(t, d, 1) <= fillHeader+end {
		t.Fatal("the cut was durable: the test proves nothing")
	}
	requireRecords(t, d, 3)
	w = openTail(t, d.WALFS())
	if w.DiscardedTail() != nil || segmentSize(t, d, 1) != fillHeader+end {
		t.Errorf("the open reports %v and leaves %d bytes, want no report and %d", w.DiscardedTail(), segmentSize(t, d, 1), fillHeader+end)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestSegmentWithSuccessorEndsAtItsLastFrame: when the first frame of a segment is written, the one before
// ends at its last frame, durably. Zeros there would prove that frames are missing (W3).
func TestSegmentWithSuccessorEndsAtItsLastFrame(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	sizes := map[uint64]int64{} // durable, when its successor got its first frame
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind != faultfs.KindWrite || op.Off != fillHeader {
			return nil
		}
		for no := uint64(2); no <= 3; no++ {
			if op.Path == fillSegment(no) {
				sizes[no-1], _ = d.DurableSize(fillSegment(no - 1))
			}
		}
		return nil
	})
	w := openTail(t, c.WALFS(d.WALFS()))
	const records = 300
	for n := uint64(1); n <= records; n++ {
		mustAdd(t, w, n, 8000)
	}
	d.CrashProcess()
	_ = w.Close() // the dead process
	ends := map[uint64]int64{}
	next := [...]int64{0, segmentStart(t, d, 2), segmentStart(t, d, 3), -1} // where each segment starts
	no, start := uint64(0), int64(0)
	for _, f := range requireRecords(t, d, records) {
		if next[no] == int64(f.Pos) {
			no, start = no+1, int64(f.Pos)
		}
		ends[no] = fillHeader + int64(f.Pos) + int64(wal.PagedHeaderSize+len(f.Payload)) - start
	}
	if len(sizes) != 2 {
		t.Fatalf("%d segments were left, want 2", len(sizes))
	}
	for no, size := range sizes {
		if size != ends[no] {
			t.Errorf("segment %d has %d durable bytes when the next one begins, its last frame ends at %d", no, size, ends[no])
		}
	}
}

// segmentStart returns the position of the first frame of segment no, or -1.
func segmentStart(t *testing.T, d *simdisk.Disk, no uint64) int64 {
	t.Helper()
	b, err := d.ReadFile(fillSegment(no))
	if err != nil || len(b) <= fillHeader {
		return -1
	}
	f, err := wal.DecodePaged(bytes.NewReader(b[fillHeader:]))
	if err != nil {
		return -1
	}
	return int64(f.Pos)
}

// TestPowerFailureInRollover: the power fails at each change of the log around the end of a filled segment,
// with any part of the unsynced sectors on the disk. Every acknowledged record stays.
func TestPowerFailureInRollover(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const size, before = 8000, 128 // records that leave the first segment almost full
	switched := 0
	for at := 1; ; at++ {
		d := tailDisk(t, r.Uint64())
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		left, dead := 0, false
		c.FailOnSerial(func(op faultfs.Op) error {
			if dead {
				return errors.New("the machine is off")
			}
			switch op.Kind {
			case faultfs.KindWrite, faultfs.KindTruncate, faultfs.KindSync, faultfs.KindSyncDir:
			default:
				return nil
			}
			if left == 0 || !strings.HasPrefix(op.Path, wal.SegmentDir(tailDir+"/wal")) {
				return nil
			}
			left--
			if left > 0 {
				return nil
			}
			dead = true
			if op.Kind == faultfs.KindSync {
				d.SyncBegun(op.Path)
			}
			share := r.IntN(5)
			d.CrashHostSectors(func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(2) == 0 })
			return errors.New("the power failed")
		})
		w := openTail(t, c.WALFS(d.WALFS()))
		acked := 0
		for n := 1; n <= before+8; n++ {
			if n == before {
				left = at
			}
			if _, err := addSynced(w, uint64(n), size); err != nil {
				if !dead {
					t.Fatalf("record %d: %v", n, err)
				}
				break
			}
			acked = n
		}
		_ = w.Close() // the dead machine
		if !dead {
			break // fewer changes than that
		}
		if segmentStart(t, d, 2) >= 0 {
			switched++
		}
		where := fmt.Sprintf("power failure at change %d, %d records acknowledged", at, acked)
		w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		frames, _, err := readLog(d)
		if err != nil || len(frames) < acked {
			t.Fatalf("%s: the log holds %d records and ends with %v", where, len(frames), err)
		}
		requireRecords(t, d, len(frames))
	}
	if switched == 0 {
		t.Fatal("no power failure came after the switch of the segment")
	}
}

// TestFullDiskInTheFill: a disk with room for the commit and not for the zeros gives the space back, and the
// commits go on. The segment gets no other fill.
func TestFullDiskInTheFill(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	w := openTail(t, d.WALFS())
	d.SetCapacity(d.Bytes()+20_000, false)
	const records = 100
	for n := uint64(1); n <= records; n++ {
		if n == 50 {
			d.SetCapacity(0, false) // room again
		}
		if end := mustAdd(t, w, n, 100); segmentSize(t, d, 1) != fillHeader+end {
			t.Fatalf("record %d: the segment has %d bytes, its last frame ends at %d", n, segmentSize(t, d, 1), fillHeader+end)
		}
	}
	d.CrashHost()
	_ = w.Close() // the dead machine
	requireRecords(t, d, records)
}

// TestFailedCutStopsTheWriter: when the file cannot be cut after a failed fill, the writer stops as it does for a
// failed write, and the log keeps what was acknowledged.
func TestFailedCutStopsTheWriter(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	armed, cuts := false, 0
	c.FailOnSerial(func(op faultfs.Op) error {
		switch {
		case !armed || filepath.Ext(op.Path) != ".wal":
		case op.Kind == faultfs.KindWrite && op.Len >= 4096: // the zeros
			return syscall.ENOSPC
		case op.Kind == faultfs.KindTruncate:
			cuts++
			if cuts == 1 {
				return syscall.EIO
			}
		}
		return nil
	})
	w := openTail(t, c.WALFS(d.WALFS()))
	armed = true
	if _, err := addSynced(w, 1, 100); !errors.Is(err, wal.ErrDurabilityFailed) || !errors.Is(err, syscall.EIO) || w.Poisoned() == nil {
		t.Fatalf("the first commit: %v, want a stopped writer", err)
	}
	if err := w.Close(); !errors.Is(err, wal.ErrDurabilityFailed) {
		t.Errorf("close of the stopped writer: %v", err)
	}
	d.CrashHost()
	w = openTail(t, d.WALFS())
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	requireRecords(t, d, 0)
}

// TestDirectFrameOverTheFill: a frame that bypasses the buffer goes over the zeros. Without space it is
// refused as before, and the commits go on.
func TestDirectFrameOverTheFill(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, env.Rand().Uint64())
	w := openTail(t, d.WALFS())
	mustAdd(t, w, 1, 100)
	large := int(wal.MinBufferBytes)/2 + 1000
	d.SetCapacity(d.Bytes()+int64(large)/2, false)
	if _, err := addSynced(w, 2, large); !errors.Is(err, wal.ErrNoRoom) {
		t.Fatalf("a large frame on a full disk: %v, want ErrNoRoom", err)
	}
	mustAdd(t, w, 2, 100)
	d.SetCapacity(0, false)
	mustAdd(t, w, 3, large)
	mustAdd(t, w, 4, 100)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	requireRecords(t, d, 4)
}
