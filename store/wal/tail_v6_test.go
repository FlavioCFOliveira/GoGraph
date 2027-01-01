package wal_test

// Tests of the end of a paged log (rmp #3996, storage format §14.8): what a power failure
// can leave always opens and keeps every acknowledged record, and damage of durable bytes
// is refused or reported, never taken for the end of the log.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const tailDir = "/sim/store"

var tailOpts = wal.Options{FrameVersion: wal.PagedVersion, SegmentSize: wal.MinSegmentSize, BufferBytes: wal.MinBufferBytes, StoreID: 7, RefuseUncleanTail: true}

func tailDisk(t *testing.T, seed uint64) *simdisk.Disk {
	t.Helper()
	d := simdisk.NewDisk(seed, 0)
	if err := errors.Join(d.MkdirAll(tailDir, 0), d.DirSync("/sim"), d.DirSync("/")); err != nil {
		t.Fatal(err)
	}
	return d
}

// payload returns record n: its number, then size bytes drawn from it.
func payload(n uint64, size int) []byte {
	b := binary.LittleEndian.AppendUint64(nil, n)
	r := rand.New(rand.NewPCG(n, 1)) //nolint:gosec // G404: test data
	for len(b) < 8+size {
		b = binary.LittleEndian.AppendUint64(b, r.Uint64()|0x0101010101010101) // no zero byte, so no sector looks unwritten by chance
	}
	return b[:8+size]
}

func logRecord(w *wal.Writer, p []byte) (int64, error) {
	return w.AppendRecordFPIWith(nil, func(int64) ([]byte, error) { return p, nil })
}

func readLog(d *simdisk.Disk) (frames []wal.Frame, lg *wal.Log, err error) {
	lg, err = wal.OpenLogFSWithOptions(d.LogFS(), tailDir+"/wal", wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		return nil, nil, err
	}
	for f := range lg.Frames() {
		frames = append(frames, f)
	}
	err = lg.TailError()
	return frames, lg, err
}

// TestPowerFailureNeverRefusesTheLog (T1): the power fails before some fsync of the log,
// with any part of the unsynced sectors on the disk and either file size. The next open
// succeeds and holds every acknowledged record, several times in a row.
func TestPowerFailureNeverRefusesTheLog(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	torn, cut := int64(0), 0
	for range testfw.AtLeast(r, 20) {
		d := tailDisk(t, r.Uint64())
		var want []uint64 // the records that must be there, in order
		next := uint64(1)
		for range 4 {
			left := 1 + r.IntN(12) // fsyncs of a segment before the power fails
			c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
			dead := false
			c.FailOnSerial(func(op faultfs.Op) error {
				if dead {
					return errors.New("the machine is off")
				}
				if op.Kind != faultfs.KindSync || filepath.Ext(op.Path) != ".wal" {
					return nil
				}
				left--
				if left > 0 {
					return nil
				}
				dead = true
				share := r.IntN(5) // of the sectors, in quarters
				d.CrashHostSectors(func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(3) > 0 })
				torn += d.LastCrashTornSectors()
				return errors.New("the power failed")
			})
			w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", tailOpts)
			if err != nil && !dead {
				t.Fatalf("open after a power failure: %v", err)
			}
			tried := next
			for err == nil && !dead {
				var lsn int64
				for range 1 + r.IntN(4) {
					size := []int{r.IntN(100), r.IntN(100), r.IntN(3000), r.IntN(3000), r.IntN(40000), r.IntN(900 << 10 / (1 + 5*r.IntN(2)))}[r.IntN(6)]
					if lsn, err = logRecord(w, payload(tried, size)); err != nil {
						break
					}
					tried++
				}
				if err == nil && r.IntN(4) > 0 {
					if err = w.SyncGroup(lsn); err == nil && !dead {
						for ; next < tried; next++ {
							want = append(want, next)
						}
					}
				}
			}
			if w != nil {
				_ = w.Close() // the dead machine
			}
			frames, lg, err := readLog(d)
			if err != nil && !errors.Is(err, wal.ErrTornFrame) {
				t.Fatalf("the log after a power failure: %v", err)
			}
			if lg.Discarded() != nil {
				cut++
			}
			if len(frames) < len(want) {
				t.Fatalf("%d records left of %d acknowledged", len(frames), len(want))
			}
			// Unacknowledged records may have survived; they are part of the log now.
			for i, f := range frames {
				n := binary.LittleEndian.Uint64(f.Payload)
				if i < len(want) && n != want[i] {
					t.Fatalf("record %d is number %d, want %d", i, n, want[i])
				}
				if !bytes.Equal(f.Payload, payload(n, len(f.Payload)-8)) {
					t.Fatalf("record %d has other content", n)
				}
				if i >= len(want) {
					want = append(want, n)
				}
			}
			next = tried
		}
	}
	if torn == 0 || cut == 0 {
		t.Fatalf("%d sectors kept, %d tails cut: the test proves nothing", torn, cut)
	}
	t.Logf("%d sectors kept, %d tails cut", torn, cut)
}

// damageStore writes a log with a checkpoint in the middle and returns the disk, the
// bytes of its only segment, and its frames.
func damageStore(t *testing.T, r *rand.Rand) (*simdisk.Disk, []byte, []wal.Frame) {
	t.Helper()
	d := tailDisk(t, 1)
	w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
	if err != nil {
		t.Fatal(err)
	}
	for n := uint64(1); n <= 16; n++ {
		lsn, err := logRecord(w, payload(n, r.IntN(1500)))
		if err == nil {
			err = w.SyncGroup(lsn)
		}
		if err == nil && n == 8 {
			var p0 int64
			if p0, err = w.BeginCheckpoint(); err == nil {
				err = w.MarkCheckpoint(p0, p0)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	frames, _, err := readLog(d)
	if err != nil || len(frames) != 16 {
		t.Fatalf("%d frames, %v", len(frames), err)
	}
	b, err := d.ReadFile(wal.SegmentPath(tailDir+"/wal", 1))
	if err != nil {
		t.Fatal(err)
	}
	return d, b, frames
}

// putSegment replaces the bytes of the segment, durably.
func putSegment(t *testing.T, d *simdisk.Disk, b []byte) {
	t.Helper()
	path := wal.SegmentPath(tailDir+"/wal", 1)
	if err := d.TruncatePath(path, 0); err != nil {
		t.Fatal(err)
	}
	f, err := d.WALFS().OpenFile(path, os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
}

// TestDamageOfDurableBytesIsNeverSilent (T2): every bit of the header of the last frame, a
// bit of every byte of its payload, every sector,
// and every cut. The log is refused, or it reports what it leaves out; only a cut exactly
// between two frames after the last checkpoint (U2), and zeros from there to the end (U1), cannot be seen.
func TestDamageOfDurableBytesIsNeverSilent(t *testing.T) {
	env := testfw.Begin(t)
	d, good, frames := damageStore(t, env.Rand())
	last := frames[len(frames)-1]
	const header = 32
	ends := map[int]bool{header: true}
	for _, f := range frames {
		ends[header+int(f.Pos)+wal.PagedHeaderSize+len(f.Payload)] = true
	}
	ends0 := header + wal.PagedHeaderSize + len(frames[0].Payload)
	refused, reported := 0, 0
	try := func(what string, b []byte, boundary bool) {
		putSegment(t, d, b)
		got, lg, err := readLog(d)
		if len(got) == len(frames) && err == nil {
			t.Fatalf("%s: not noticed", what)
		}
		var damage *wal.LogDamageError
		switch {
		case err == nil:
			end := header + int(lg.TailOffset())
			if zeros := end < len(b) && end >= header+int(frames[8].Pos) && bytes.Equal(b[end:], make([]byte, len(b)-end)); !boundary && !zeros {
				t.Fatalf("%s: %d of %d records left, without an error", what, len(got), len(frames))
			}
		case errors.Is(err, wal.ErrSegmentGap) && len(b) < ends0:
			refused++ // no whole frame is left, but the control file names a redo position
		case errors.Is(err, wal.ErrTornFrame):
			reported++
			if lg.TailOffset() < int64(frames[8].Pos) {
				t.Fatalf("%s: records below the checkpoint are left out as an unsynced tail: %v", what, err)
			}
		case errors.As(err, &damage):
			refused++
			if damage.End != lg.TailOffset() || damage.Witness == "" || !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("%s: %+v", what, damage)
			}
		case errors.Is(err, pagefile.ErrFormat):
			refused++ // the checksum of a changed header cannot match, so this never happens here
			t.Fatalf("%s: %v", what, err)
		default:
			t.Fatalf("%s: %v", what, err)
		}
	}
	from := header + int(last.Pos)
	for i := from; i < len(good); i++ {
		for bit := range 8 {
			if i >= from+wal.PagedHeaderSize && bit != i%8 {
				continue // one bit of each payload byte: one checksum covers them all
			}
			b := bytes.Clone(good)
			b[i] ^= 1 << bit
			try(fmt.Sprintf("bit %d of byte %d", bit, i), b, false)
		}
	}
	if reported != 0 {
		t.Errorf("%d flipped bits of the last frame were taken for an unsynced tail", reported)
	}
	for off := 512; off < len(good); off += 512 {
		b := bytes.Clone(good)
		clear(b[off:min(off+512, len(b))])
		try(fmt.Sprintf("sector at %d zeroed", off), b, false)
		try(fmt.Sprintf("cut at %d", off), good[:off], ends[off])
	}
	for end := range ends {
		if end < len(good) {
			try(fmt.Sprintf("cut between frames at %d", end), good[:end], end >= header+int(frames[8].Pos))
		}
	}
	if refused == 0 || reported == 0 {
		t.Errorf("%d refused, %d reported", refused, reported)
	}
	t.Logf("%d refused, %d reported as cut", refused, reported)
}

// TestWitnesses: each proof that the log went on, alone.
func TestWitnesses(t *testing.T) {
	env := testfw.Begin(t)
	d, good, frames := damageStore(t, env.Rand())
	const header = 32
	at := func(i int) int { return header + int(frames[i].Pos) }
	check := func(what string, b []byte, rule string, durable int64) {
		t.Helper()
		putSegment(t, d, b)
		_, _, err := readLog(d)
		var damage *wal.LogDamageError
		if !errors.As(err, &damage) || damage.Rule != rule || damage.DurableTo != durable {
			t.Errorf("%s: %+v (%v), want rule %s and durable to %d", what, damage, err, rule, durable)
		}
		if errors.Is(err, wal.ErrTornFrame) {
			t.Errorf("%s: %v passes for an unsynced tail", what, err)
		}
		// The writer refuses it too, and leaves every byte as it is.
		w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
		if err == nil {
			_ = w.Close()
		}
		if !errors.Is(err, wal.ErrUncleanTail) || !errors.As(err, &damage) {
			t.Errorf("%s: the writer opened with %v, want the damage", what, err)
		}
		if now, err := d.ReadFile(wal.SegmentPath(tailDir+"/wal", 1)); err != nil || !bytes.Equal(now, b) {
			t.Errorf("%s: the refused open changed the segment (%v)", what, err)
		}
	}
	// W1: the log ends below the last checkpoint.
	check("control file", good[:at(5)], wal.RuleProved, int64(frames[8].Pos))
	// W2: a hole of zeros before frames of later rounds.
	b := bytes.Clone(good)
	clear(b[at(10):at(11)])
	check("later frame", b, wal.RuleProved, int64(frames[15].DurablePos))
	// C5: the last frame changed, and nothing after it.
	b = bytes.Clone(good)
	b[len(b)-1] ^= 1
	check("changed last frame", b, wal.RuleChanged, int64(frames[15].Pos))
	// A frame of a newer format is a format error, not the end of the log.
	b = bytes.Clone(good)
	resealFrame(b[at(15):], func(h []byte) { h[4]++ })
	putSegment(t, d, b)
	if _, _, err := readLog(d); !errors.Is(err, pagefile.ErrFormat) || errors.Is(err, wal.ErrTornFrame) {
		t.Errorf("a frame of an unknown version: %v", err)
	}
}

// TestLogInsideAValueProvesNothing: the bytes of this very log inside the last, unsynced
// record do not make it look like a log that goes on.
func TestLogInsideAValueProvesNothing(t *testing.T) {
	env := testfw.Begin(t)
	d, good, frames := damageStore(t, env.Rand())
	w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := logRecord(w, good); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := d.ReadFile(wal.SegmentPath(tailDir+"/wal", 1))
	if err != nil {
		t.Fatal(err)
	}
	putSegment(t, d, b[:len(b)-100]) // the end was never written
	got, lg, err := readLog(d)
	if !errors.Is(err, wal.ErrTornFrame) || len(got) != len(frames) || lg.Discarded() == nil || lg.Discarded().Frames != 0 {
		t.Errorf("%d frames, %v, %+v", len(got), err, lg.Discarded())
	}
}

// TestWriteBoundaries (T3): every write to a segment ends at a frame or at a multiple of
// 4096 bytes, over turns of the buffer and with frames larger than half of it.
func TestWriteBoundaries(t *testing.T) {
	env := testfw.Begin(t)
	d := tailDisk(t, 1)
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	var mu sync.Mutex
	ends := map[string][]int64{}
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindWrite && filepath.Ext(op.Path) == ".wal" {
			mu.Lock()
			ends[op.Path] = append(ends[op.Path], op.Off+int64(op.Len)) // zeros too, which later writes go over
			mu.Unlock()
		}
		return nil
	})
	w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", tailOpts)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		r := env.Fork()
		wg.Go(func() {
			for i := range 60 {
				size := r.IntN(200)
				switch r.IntN(6) {
				case 0:
					size = int(wal.MinBufferBytes)/2 + r.IntN(50000) // written without the buffer
				case 1, 2:
					size = r.IntN(20000)
				}
				lsn, err := logRecord(w, payload(uint64(g*1000+i), size))
				if err == nil && r.IntN(3) == 0 {
					err = w.SyncGroup(lsn)
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	frames, _, err := readLog(d)
	if err != nil {
		t.Fatal(err)
	}
	inside, segments, direct := 0, 0, 0
	first := 0
	for no := uint64(1); first < len(frames); no++ {
		path := wal.SegmentPath(tailDir+"/wal", no)
		b, err := d.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		segments++
		frameEnd := map[int64]bool{32: true}
		off := int64(32)
		for ; first < len(frames) && off < int64(len(b)); first++ {
			if len(frames[first].Payload) > int(wal.MinBufferBytes)/2 {
				direct++
			}
			off += int64(wal.PagedHeaderSize + len(frames[first].Payload))
			frameEnd[off] = true
		}
		for _, e := range ends[path] {
			if !frameEnd[e] {
				inside++
				if e%4096 != 0 {
					t.Fatalf("a write to segment %d ends at %d, inside a frame", no, e)
				}
			}
		}
	}
	if inside == 0 || direct == 0 || segments < 3 {
		t.Fatalf("%d writes ended inside a frame, %d direct frames, %d segments: the test proves nothing", inside, direct, segments)
	}
}
