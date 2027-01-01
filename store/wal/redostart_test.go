package wal_test

// Tests of the start of a log at the redo point of the control file (redostart.go). Layer: short.

import (
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/logstart"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// logOver reads a log through a WAL backend.
type logOver struct{ faultfs.WALBackend }

func (l logOver) Open(path string) (io.ReadCloser, error) { return l.OpenFile(path, os.O_RDONLY) }

// readAtRedo reads the log as recovery does.
func readAtRedo(t *testing.T, fs wal.LogFS) ([]wal.Frame, *wal.Log, error) {
	t.Helper()
	lg, err := wal.OpenLogFSCtx(logstart.AtRedoPoint(t.Context()), fs, tailDir+"/wal", wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		return nil, nil, err
	}
	var frames []wal.Frame
	for f := range lg.Frames() {
		f.Payload = slices.Clone(f.Payload) // it is valid until the next frame
		frames = append(frames, f)
	}
	tailErr := lg.TailError()
	return frames, lg, tailErr
}

// redoLog writes a closed log of one segment with redoOld records of 20 KB below the redo point and after
// records above it. shift moves the redo point of the control file.
const redoOld = 30

func redoLog(t *testing.T, seed uint64, after int, shift int64) *simdisk.Disk {
	t.Helper()
	d := tailDisk(t, seed)
	w := openTail(t, d.WALFS())
	for n := uint64(1); n <= redoOld; n++ {
		mustAdd(t, w, n, 20_000)
	}
	p0, err := w.BeginCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	floor := p0
	for n := range after {
		floor = mustAdd(t, w, uint64(redoOld+1+n), 300)
	}
	if err := w.MarkCheckpoint(p0+shift, floor); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestOpenReadsFromTheRedoPoint: both readers of an open read nothing between the first frame of the segment
// and the header of the last frame before the redo point.
func TestOpenReadsFromTheRedoPoint(t *testing.T) {
	env := testfw.Begin(t)
	d := redoLog(t, env.Rand().Uint64(), 4, 0)
	all, _, err := readLog(d)
	if err != nil || len(all) != redoOld+4 {
		t.Fatalf("%d records, %v", len(all), err)
	}
	link := int64(fillHeader) + int64(all[redoOld-1].Pos) // the header that is looked at for the link
	for _, tc := range []struct {
		name string
		read func(fs *faultfs.WALFS) error
	}{
		{"writer", func(fs *faultfs.WALFS) error {
			w, err := wal.OpenFSWithOptions(fs, tailDir+"/wal", tailOpts)
			if err != nil {
				return err
			}
			return w.Close()
		}},
		{"recovery", func(fs *faultfs.WALFS) error {
			frames, _, err := readAtRedo(t, logOver{fs})
			if err == nil && len(frames) != 4 {
				err = errors.New("another number of records than those from the redo point on")
			}
			return err
		}},
	} {
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		reads, below := 0, []int64{}
		c.FailOnSerial(func(op faultfs.Op) error {
			if op.Kind == faultfs.KindRead && op.Path == fillSegment(1) {
				reads++
				// The first frame of the segment gives the position of all others.
				if first := int64(all[1].Pos) + fillHeader + 4096; op.Off >= first && op.Off < link {
					below = append(below, op.Off)
				}
			}
			return nil
		})
		if err := tc.read(c.WALFS(d.WALFS())); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if reads == 0 || len(below) != 0 {
			t.Errorf("%s: %d reads of the segment, below the redo point at %v, want none there", tc.name, reads, below)
		}
	}
}

// TestDamageAroundTheRedoPoint: damage from the redo point on is found by every reader, at the same place. Damage
// below it no longer keeps a store from its open, unless it touches what the open still checks, and the full
// reader, that of gograph-check, finds it.
func TestDamageAroundTheRedoPoint(t *testing.T) {
	env := testfw.Begin(t)
	d := redoLog(t, env.Rand().Uint64(), 4, 0)
	all, _, err := readLog(d)
	if err != nil {
		t.Fatal(err)
	}
	good, err := d.ReadFile(fillSegment(1))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		frame int // the damaged one, by index; redoOld is the one at the redo point
		off   int // in the frame
		opens bool
	}{
		{"first frame of the segment", 0, wal.PagedHeaderSize + 9, false},
		{"record below the redo point", 7, wal.PagedHeaderSize + 9, true},
		{"header below the redo point", 7, 9, true},
		{"record before the redo point", redoOld - 1, wal.PagedHeaderSize + 9, true},
		{"header before the redo point", redoOld - 1, 9, false},
		{"header at the redo point", redoOld, 9, false},
		{"record at the redo point", redoOld, wal.PagedHeaderSize + 9, false},
		{"record after the redo point", redoOld + 2, wal.PagedHeaderSize + 9, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := slices.Clone(good)
			b[fillHeader+int(all[tc.frame].Pos)+tc.off] ^= 1
			putSegment(t, d, b)
			var full, redo *wal.LogDamageError
			_, _, err := readLog(d)
			if !errors.As(err, &full) || full.End != int64(all[tc.frame].Pos) {
				t.Fatalf("the full reader: %v, want damage at %d", err, all[tc.frame].Pos)
			}
			frames, lg, err := readAtRedo(t, d.LogFS())
			var werrs [2]error // of the writer, and of the writer of a copy, which writes the whole segment again
			for i := range werrs {
				o := tailOpts
				o.Copied = i == 1
				w, werr := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", o)
				if werrs[i] = werr; werr == nil {
					if err := w.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.opens {
				if err != nil || len(frames) != 4 || lg.TailOffset() != int64(lastEnd(all)) {
					t.Errorf("recovery reads %d records to %v, want 4 and a clean end", len(frames), err)
				}
				if err := errors.Join(werrs[:]...); err != nil {
					t.Errorf("the writer: %v", err)
				}
				if now, err := d.ReadFile(fillSegment(1)); err != nil || !slices.Equal(now, b) {
					t.Errorf("the open changed the segment (%v)", err)
				}
				return
			}
			if !errors.As(err, &redo) || redo.End != full.End || redo.Rule != full.Rule {
				t.Errorf("recovery: %v, want %v", err, full)
			}
			for i, werr := range werrs {
				if !errors.As(werr, &redo) || redo.End != full.End || redo.Rule != full.Rule {
					t.Errorf("the writer, of a copy %t: %v, want %v", i == 1, werr, full)
				}
			}
		})
	}
}

func lastEnd(frames []wal.Frame) uint64 {
	f := frames[len(frames)-1]
	return f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload))
}

// TestRedoPointWithoutAFrame: where no frame begins at the redo point the log is read from its start, as before, so
// recovery gives the error that it has always given; and a log that ends there goes on.
func TestRedoPointWithoutAFrame(t *testing.T) {
	env := testfw.Begin(t)
	for _, tc := range []struct {
		name  string
		after int
		shift int64
	}{
		{"inside a frame", 4, -7},
		{"at the end of the log", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := redoLog(t, env.Rand().Uint64(), tc.after, tc.shift)
			frames, lg, err := readAtRedo(t, d.LogFS())
			if err != nil || len(frames) != redoOld+tc.after || lg.LastFramePos() != int64(frames[len(frames)-1].Pos) {
				t.Fatalf("%d records, %v, want all %d", len(frames), err, redoOld+tc.after)
			}
			w := openTail(t, d.WALFS())
			mustAdd(t, w, uint64(redoOld+tc.after+1), 10)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			requireRecords(t, d, redoOld+tc.after+1)
		})
	}
}

// TestAppendAfterShortOpen: a writer that began at the redo point links its next frame to the last one, over
// several opens.
func TestAppendAfterShortOpen(t *testing.T) {
	env := testfw.Begin(t)
	d := redoLog(t, env.Rand().Uint64(), 1, 0)
	n := redoOld + 1
	for range 3 {
		w := openTail(t, d.WALFS())
		n++
		mustAdd(t, w, uint64(n), 50)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	requireRecords(t, d, n)
}
