package walconf

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Target is one WAL filesystem backend, built fresh for every test by a
// Factory.
type Target struct {
	// FS is the backend the writer runs over; the suite wraps it in faultfs.
	FS faultfs.WALBackend
	// LogFS reads the same files for wal.OpenLogFSWithOptions and
	// wal.ReadControlFS.
	LogFS wal.LogFS
	// Crash, when non-nil, simulates a host crash: every byte not made
	// durable by a successful fsync is lost. It returns the target of the
	// next process incarnation; handles opened before it are dead.
	Crash func() *Target
	// Locate, when non-nil, locates the frames of a log of frames up to
	// wal.CurrentVersion on this backend (internal/waltest.LocateFrames on
	// the operating system); the suite cross-checks its own locator with it.
	Locate func(walPath string) ([]waltest.FrameLoc, error)
	// Dir is the directory under which the suite places its logs.
	Dir string
}

// Factory builds a fresh, empty Target for one test.
type Factory func(t *testing.T, env *testfw.Env) *Target

// version is one frame version the rows run for.
type version struct {
	name string
	v    uint16
}

var versions = []version{{"v4", wal.CurrentVersion}, {"v5", wal.PagedVersion}}

// Workload sizes of the short layer.
const (
	segSize        = wal.MinSegmentSize
	shortSeeds     = 20
	soakSeeds      = 200
	groupOps       = 40
	recordHeader   = wal.RecordHeaderBytes
	frameHeader    = wal.HeaderSizeV2
	maxSmallFrame  = 512
	maxMediumFrame = 32 << 10
)

// Run runs the WAL contract rows over the targets newTarget builds. It must
// be called on the test goroutine.
func Run(t *testing.T, newTarget Factory) {
	t.Helper()
	rows := []struct {
		name string
		fn   func(t *testing.T, env *testfw.Env, newTarget Factory, v version)
	}{
		{"append-scan", runAppendScan},
		{"crash-prefix", runCrashPrefix},
		{"torn-tail", runTornTail},
		{"corrupt-inside", runCorruptInside},
		{"fail-stop", runFailStop},
		{"group-commit", runGroupCommit},
		{"control", runControl},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			testfw.Begin(t)
			for _, v := range versions {
				t.Run(v.name, func(t *testing.T) {
					env := testfw.Begin(t)
					row.fn(t, env, newTarget, v)
				})
			}
		})
	}
}

// world is one target with the faultfs wrapper the writer runs over.
type world struct {
	t       *testing.T
	env     *testfw.Env
	tg      *Target
	ffs     *faultfs.WALFS
	walPath string
	v       version
}

// newWorld builds a target, wraps its backend in a transparent faultfs
// wrapper whose handles must all be closed when the test ends.
func newWorld(t *testing.T, env *testfw.Env, newTarget Factory, v version) *world {
	t.Helper()
	tg := newTarget(t, env)
	w := &world{t: t, env: env, tg: tg, v: v, walPath: tg.Dir + "/wal"}
	w.ffs = faultfs.NewWALFS(tg.FS, faultfs.Config{Rand: env.Fork()})
	t.Cleanup(func() { w.ffs.CheckClosed(t) })
	return w
}

// open opens a writer over fsys.
func (w *world) open(fsys faultfs.WALBackend, refuseUnclean bool, storeID uint64) (*wal.Writer, error) {
	opts := wal.Options{SegmentSize: segSize, FrameVersion: w.v.v, RefuseUncleanTail: refuseUnclean}
	if w.v.v == wal.PagedVersion {
		opts.BufferBytes = wal.MinBufferBytes
		opts.StoreID = storeID
	}
	return wal.OpenFSWithOptions(fsys, w.walPath, opts)
}

// mustOpen opens a writer over the world's faultfs wrapper or fails.
func (w *world) mustOpen(refuseUnclean bool) *wal.Writer {
	w.t.Helper()
	wr, err := w.open(w.ffs, refuseUnclean, 0)
	if err != nil {
		w.t.Fatalf("walconf: open %s writer (RefuseUncleanTail=%v): %v", w.v.name, refuseUnclean, err)
	}
	return wr
}

// crashOrClose closes wr and, when the target simulates crashes, crashes the
// host and moves to the next incarnation. It returns whether it crashed.
func (w *world) crashOrClose(wr *wal.Writer, closeMustSucceed bool) bool {
	w.t.Helper()
	if w.tg.Crash != nil {
		next := w.tg.Crash()
		// The writer's handles died with the host: Close stops its goroutines
		// and reports the dead handles, which is the expected outcome.
		_ = wr.Close()
		w.tg = next
		return true
	}
	if err := wr.Close(); err != nil && closeMustSucceed {
		w.t.Fatalf("walconf: Close: %v", err)
	}
	return false
}

// payload builds the frame payload of body for the world's version: body
// itself for v4, a SYS record whose main data is body for v5.
func (w *world) payload(r *rand.Rand, body []byte) []byte {
	if w.v.v != wal.PagedVersion {
		return body
	}
	rec, err := wal.EncodeRecord(nil, &wal.Record{Type: wal.RecSys, TxID: r.Uint64() >> 1, Main: body})
	if err != nil {
		w.t.Fatalf("walconf: EncodeRecord: %v", err)
	}
	return rec
}

// appendFrame appends one frame and returns its durability watermark.
func (w *world) appendFrame(wr *wal.Writer, p []byte) (int64, error) {
	if w.v.v == wal.PagedVersion {
		return wr.AppendRecord(p)
	}
	return wr.AppendRun(func(emit func([]byte) error) error { return emit(p) })
}

// drawBody draws a frame body whose frame size is biased around the segment
// size: mostly small, some medium, rarely within 4 KiB of a whole segment.
func drawBody(r *rand.Rand, tag []byte) []byte {
	var n int
	switch x := r.IntN(100); {
	case x < 70:
		n = 1 + r.IntN(maxSmallFrame)
	case x < 92:
		n = maxSmallFrame + r.IntN(maxMediumFrame)
	default:
		n = int(segSize) - waltest.SegmentHeaderSize - frameHeader - recordHeader + r.IntN(8193) - 4096
	}
	n = max(n, len(tag)+1)
	b := make([]byte, n)
	copy(b, tag)
	for i := len(tag); i < n; i += 8 {
		var w [8]byte
		binary.LittleEndian.PutUint64(w[:], r.Uint64())
		copy(b[i:], w[:])
	}
	return b
}

// readLog returns the payloads of every frame the log yields and why it
// stopped.
func (w *world) readLog() ([][]byte, error) {
	w.t.Helper()
	frames, tail := w.readFrames()
	out := make([][]byte, len(frames))
	for i, f := range frames {
		out[i] = f.Payload
	}
	return out, tail
}

// readFrames returns every frame the log yields and why it stopped.
func (w *world) readFrames() ([]wal.Frame, error) {
	w.t.Helper()
	opts := wal.LogOptions{FrameVersion: w.v.v}
	lg, err := wal.OpenLogFSWithOptions(w.tg.LogFS, w.walPath, opts)
	if err != nil {
		w.t.Fatalf("walconf: OpenLogFS: %v", err)
	}
	var out []wal.Frame
	for f := range lg.Frames() {
		out = append(out, f)
	}
	tail := lg.TailError()
	if err := lg.Close(); err != nil {
		w.t.Fatalf("walconf: Log.Close: %v", err)
	}
	return out, tail
}

// checkPrefix requires got to be a prefix of appended holding at least the
// first acked frames.
func (w *world) checkPrefix(what string, got, appended [][]byte, acked int) {
	w.t.Helper()
	if len(got) < acked {
		w.t.Fatalf("walconf: %s: recovered %d frames, fewer than the %d acknowledged by Sync (of %d appended)", what, len(got), acked, len(appended))
	}
	if len(got) > len(appended) {
		w.t.Fatalf("walconf: %s: recovered %d frames, more than the %d appended", what, len(got), len(appended))
	}
	for i := range got {
		if !bytes.Equal(got[i], appended[i]) {
			w.t.Fatalf("walconf: %s: recovered frame %d (%d bytes) differs from appended frame %d (%d bytes): the log is not a prefix of the appended sequence",
				what, i, len(got[i]), i, len(appended[i]))
		}
	}
}

// Locate returns every decodable frame of every segment of the log at
// walPath on fsys/logFS, oldest first, with its file and offset, stopping in
// each segment at the first undecodable frame: internal/waltest.LocateFrames
// over any backend and both frame versions.
func Locate(fsys faultfs.WALBackend, logFS wal.LogFS, walPath string, frameVersion uint16) ([]waltest.FrameLoc, error) {
	dir := wal.SegmentDir(walPath)
	names, err := fsys.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("walconf: list %s: %w", dir, err)
	}
	slices.Sort(names)
	var out []waltest.FrameLoc
	for _, name := range names {
		if !strings.HasSuffix(name, ".wal") {
			continue
		}
		path := dir + "/" + name
		data, err := readAll(logFS, path)
		if err != nil {
			return nil, err
		}
		if len(data) < waltest.SegmentHeaderSize {
			continue
		}
		r := bytes.NewReader(data[waltest.SegmentHeaderSize:])
		for {
			off := int64(len(data)) - int64(r.Len())
			var f wal.Frame
			if frameVersion == wal.PagedVersion {
				f, err = wal.DecodePaged(r)
			} else {
				f, err = wal.Decode(r)
			}
			if err != nil {
				break
			}
			out = append(out, waltest.FrameLoc{Frame: f, Path: path, Offset: off, Size: int64(len(data)) - int64(r.Len()) - off})
		}
	}
	return out, nil
}

// readAll reads the whole file at path through logFS.
func readAll(logFS wal.LogFS, path string) ([]byte, error) {
	rc, err := logFS.Open(path)
	if err != nil {
		return nil, fmt.Errorf("walconf: open %s: %w", path, err)
	}
	b, err := io.ReadAll(rc)
	return b, errors.Join(err, rc.Close())
}

// locate runs Locate on the world's target and, when the target supplies its
// own locator for this version, requires both to agree.
func (w *world) locate() []waltest.FrameLoc {
	w.t.Helper()
	locs, err := Locate(w.tg.FS, w.tg.LogFS, w.walPath, w.v.v)
	if err != nil {
		w.t.Fatalf("walconf: Locate: %v", err)
	}
	if w.tg.Locate != nil && w.v.v != wal.PagedVersion {
		ref, err := w.tg.Locate(w.walPath)
		if err != nil {
			w.t.Fatalf("walconf: target Locate: %v", err)
		}
		if len(ref) != len(locs) {
			w.t.Fatalf("walconf: Locate found %d frames, the target's locator %d", len(locs), len(ref))
		}
		for i := range ref {
			if ref[i].Offset != locs[i].Offset || ref[i].Size != locs[i].Size || ref[i].Frame.Pos != locs[i].Frame.Pos ||
				baseName(ref[i].Path) != baseName(locs[i].Path) {
				w.t.Fatalf("walconf: frame %d located at %s+%d (%d bytes, pos %d), the target's locator says %s+%d (%d bytes, pos %d)",
					i, locs[i].Path, locs[i].Offset, locs[i].Size, locs[i].Frame.Pos, ref[i].Path, ref[i].Offset, ref[i].Size, ref[i].Frame.Pos)
			}
		}
	}
	return locs
}

func baseName(p string) string { return p[strings.LastIndexAny(p, `/\`)+1:] }

// fileOp opens path read-write through fsys, runs fn on it and syncs it, so
// the change is durable on every backend.
func fileOp(fsys faultfs.WALBackend, path string, fn func(f wal.WALFile) error) error {
	f, err := fsys.OpenFile(path, os.O_RDWR)
	if err != nil {
		return err
	}
	if err := fn(f); err != nil {
		return errors.Join(err, f.Close())
	}
	return errors.Join(f.Sync(), f.Close())
}

// appendSome appends n frames (with random Syncs) and returns the payloads
// and how many were acknowledged by a successful Sync.
func (w *world) appendSome(r *rand.Rand, wr *wal.Writer, n int, syncEvery bool) (appended [][]byte, acked int) {
	w.t.Helper()
	for i := range n {
		p := w.payload(r, drawBody(r, fmt.Appendf(nil, "f%d:", i)))
		if _, err := w.appendFrame(wr, p); err != nil {
			w.t.Fatalf("walconf: append frame %d: %v", i, err)
		}
		appended = append(appended, p)
		if syncEvery || r.IntN(3) == 0 {
			if err := wr.Sync(); err != nil {
				w.t.Fatalf("walconf: Sync: %v", err)
			}
			acked = len(appended)
		}
	}
	return appended, acked
}

// runAppendScan appends until at least two rollovers, then scans.
func runAppendScan(t *testing.T, env *testfw.Env, newTarget Factory, v version) {
	r := env.Rand()
	w := newWorld(t, env, newTarget, v)
	wr := w.mustOpen(false)
	appended, _ := w.appendSome(r, wr, testfw.IntBetween(r, 6, 24), false)
	total := 0
	for _, p := range appended {
		total += len(p) + frameHeader
	}
	for total < 2*int(segSize)+waltest.SegmentHeaderSize {
		p := w.payload(r, drawBody(r, fmt.Appendf(nil, "fill%d:", len(appended))))
		if len(p) < maxMediumFrame {
			p = w.payload(r, fmt.Appendf(make([]byte, 0, int(segSize)/3), "fill%d:%0*d", len(appended), int(segSize)/3-16, 0))
		}
		if _, err := w.appendFrame(wr, p); err != nil {
			t.Fatalf("walconf: append filler: %v", err)
		}
		appended = append(appended, p)
		total += len(p) + frameHeader
	}
	if err := wr.Sync(); err != nil {
		t.Fatalf("walconf: Sync: %v", err)
	}
	if err := wr.Close(); err != nil {
		t.Fatalf("walconf: Close: %v", err)
	}
	got, tail := w.readLog()
	if tail != nil {
		t.Fatalf("walconf: the log of %d synced frames ends with %v, want a clean end", len(appended), tail)
	}
	if len(got) != len(appended) {
		t.Fatalf("walconf: the log yields %d frames, want the %d appended", len(got), len(appended))
	}
	w.checkPrefix("append-scan", got, appended, len(appended))
	locs := w.locate()
	segs := map[string]bool{}
	for _, l := range locs {
		segs[l.Path] = true
	}
	if len(locs) != len(appended) || len(segs) < 2 {
		t.Fatalf("walconf: %d frames located in %d segments over %d bytes, want %d frames in at least 2 segments (rollover)", len(locs), len(segs), total, len(appended))
	}
	env.Logf("append-scan: %d frames, %d bytes, %d segments", len(appended), total, len(segs))
}

// runCrashPrefix runs the prefix property over many crash seeds.
func runCrashPrefix(t *testing.T, _ *testfw.Env, newTarget Factory, v version) {
	seeds := shortSeeds
	if testfw.Layer() >= testfw.Soak {
		seeds = soakSeeds
	}
	for s := range seeds {
		t.Run(fmt.Sprintf("seed=%d", s), func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			w := newWorld(t, env, newTarget, v)
			wr := w.mustOpen(false)
			n := testfw.IntBetween(r, 1, 12)
			crashAt := r.IntN(n + 1)
			appended, acked := w.appendSome(r, wr, crashAt, false)
			crashed := w.crashOrClose(wr, true)
			got, tail := w.readLog()
			w.checkPrefix(fmt.Sprintf("after crash=%v", crashed), got, appended, acked)
			if tail != nil && !errors.Is(tail, wal.ErrTornFrame) {
				t.Fatalf("walconf: after crash=%v the log stops with %v, want a clean end or a torn final frame", crashed, tail)
			}
			// Recovery's open accepts the log and appends after it.
			wr2 := w.mustOpenOn(w.tg.FS, true)
			p := w.payload(r, drawBody(r, []byte("after:")))
			if _, err := w.appendFrame(wr2, p); err != nil {
				t.Fatalf("walconf: append after recovery: %v", err)
			}
			if err := wr2.Sync(); err != nil {
				t.Fatalf("walconf: Sync after recovery: %v", err)
			}
			if err := wr2.Close(); err != nil {
				t.Fatalf("walconf: Close after recovery: %v", err)
			}
			got2, tail2 := w.readLog()
			if tail2 != nil {
				t.Fatalf("walconf: after the post-recovery append the log stops with %v", tail2)
			}
			w.checkPrefix("after the post-recovery append", got2, append(slices.Clone(got), p), len(got)+1)
			if len(got2) != len(got)+1 {
				t.Fatalf("walconf: after the post-recovery append the log holds %d frames, want %d", len(got2), len(got)+1)
			}
		})
	}
}

// mustOpenOn opens a writer over fsys wrapped in a fresh transparent faultfs
// wrapper whose handles are checked at test end.
func (w *world) mustOpenOn(fsys faultfs.WALBackend, refuseUnclean bool) *wal.Writer {
	w.t.Helper()
	ffs := faultfs.NewWALFS(fsys, faultfs.Config{Rand: w.env.Fork()})
	w.t.Cleanup(func() { ffs.CheckClosed(w.t) })
	wr, err := w.open(ffs, refuseUnclean, 0)
	if err != nil {
		w.t.Fatalf("walconf: open %s writer (RefuseUncleanTail=%v): %v", w.v.name, refuseUnclean, err)
	}
	return wr
}

// runTornTail cuts the final frame short and requires a benign torn tail.
func runTornTail(t *testing.T, env *testfw.Env, newTarget Factory, v version) {
	r := env.Rand()
	w := newWorld(t, env, newTarget, v)
	wr := w.mustOpen(false)
	appended, _ := w.appendSome(r, wr, testfw.IntBetween(r, 3, 10), true)
	if err := wr.Close(); err != nil {
		t.Fatalf("walconf: Close: %v", err)
	}
	locs := w.locate()
	if len(locs) != len(appended) {
		t.Fatalf("walconf: located %d frames, want %d", len(locs), len(appended))
	}
	last := locs[len(locs)-1]
	cut := last.Offset + 1 + r.Int64N(last.Size-1)
	if err := fileOp(w.tg.FS, last.Path, func(f wal.WALFile) error { return f.Truncate(cut) }); err != nil {
		t.Fatalf("walconf: truncate %s to %d: %v", last.Path, cut, err)
	}
	env.AddNote(fmt.Sprintf("cut=%s+%d of a %d-byte frame at %d", baseName(last.Path), cut, last.Size, last.Offset))
	got, tail := w.readLog()
	if !errors.Is(tail, wal.ErrTornFrame) {
		t.Fatalf("walconf: a final frame cut at %d of %d bytes scans with %v, want wal.ErrTornFrame", cut-last.Offset, last.Size, tail)
	}
	want := appended[:len(appended)-1]
	if len(got) != len(want) {
		t.Fatalf("walconf: the torn log yields %d frames, want %d", len(got), len(want))
	}
	w.checkPrefix("torn tail", got, want, len(want))
	wr2 := w.mustOpenOn(w.tg.FS, true)
	p := w.payload(r, drawBody(r, []byte("after-torn:")))
	if _, err := w.appendFrame(wr2, p); err != nil {
		t.Fatalf("walconf: append after a torn tail: %v", err)
	}
	if err := wr2.Sync(); err != nil {
		t.Fatalf("walconf: Sync after a torn tail: %v", err)
	}
	if err := wr2.Close(); err != nil {
		t.Fatalf("walconf: Close after a torn tail: %v", err)
	}
	got2, tail2 := w.readLog()
	if tail2 != nil {
		t.Fatalf("walconf: after appending behind a torn tail the log stops with %v", tail2)
	}
	want2 := append(slices.Clone(want), p)
	if len(got2) != len(want2) {
		t.Fatalf("walconf: after appending behind a torn tail the log yields %d frames, want %d", len(got2), len(want2))
	}
	w.checkPrefix("append behind a torn tail", got2, want2, len(want2))
}

// runCorruptInside flips a payload bit of a frame that is not the last and
// requires RefuseUncleanTail to refuse the log.
func runCorruptInside(t *testing.T, env *testfw.Env, newTarget Factory, v version) {
	r := env.Rand()
	w := newWorld(t, env, newTarget, v)
	wr := w.mustOpen(false)
	appended, _ := w.appendSome(r, wr, testfw.IntBetween(r, 4, 12), true)
	if err := wr.Close(); err != nil {
		t.Fatalf("walconf: Close: %v", err)
	}
	locs := w.locate()
	if len(locs) != len(appended) {
		t.Fatalf("walconf: located %d frames, want %d", len(locs), len(appended))
	}
	idx := r.IntN(len(locs) - 1)
	loc := locs[idx]
	off := loc.Offset + frameHeader + r.Int64N(int64(len(loc.Frame.Payload)))
	bit := byte(1) << r.IntN(8)
	env.AddNote(fmt.Sprintf("flip=frame %d of %d, %s+%d bit %#x", idx, len(locs), baseName(loc.Path), off, bit))
	err := fileOp(w.tg.FS, loc.Path, func(f wal.WALFile) error {
		var b [1]byte
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.ReadFull(f, b[:]); err != nil {
			return err
		}
		b[0] ^= bit
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return err
		}
		_, err := f.Write(b[:])
		return err
	})
	if err != nil {
		t.Fatalf("walconf: flip a bit of %s at %d: %v", loc.Path, off, err)
	}
	// The reader refuses the damage either at open (a segment whose first
	// frame is unreadable leaves the oldest retained position in no segment:
	// wal.ErrSegmentGap) or while scanning (a corruption tail error after the
	// intact prefix).
	if lg, openErr := wal.OpenLogFSWithOptions(w.tg.LogFS, w.walPath, wal.LogOptions{FrameVersion: v.v}); openErr != nil {
		env.Logf("corrupt-inside: the reader refused the log at open: %v", openErr)
	} else {
		var got [][]byte
		for f := range lg.Frames() {
			got = append(got, f.Payload)
		}
		tail := lg.TailError()
		if err := lg.Close(); err != nil {
			t.Fatalf("walconf: Log.Close: %v", err)
		}
		if tail == nil || errors.Is(tail, wal.ErrTornFrame) {
			t.Fatalf("walconf: a log with frame %d of %d corrupted scans with %v, want a corruption error", idx, len(locs), tail)
		}
		if len(got) != idx {
			t.Fatalf("walconf: the corrupted log yields %d frames, want the %d before the damage", len(got), idx)
		}
		w.checkPrefix("corrupt inside", got, appended, idx)
	}
	before := w.snapshot()
	ffs := faultfs.NewWALFS(w.tg.FS, faultfs.Config{Rand: env.Fork()})
	t.Cleanup(func() { ffs.CheckClosed(t) })
	wr2, err := w.open(ffs, true, 0)
	if err == nil {
		closeErr := wr2.Close()
		t.Fatalf("walconf: RefuseUncleanTail accepted a log whose frame %d of %d is corrupt (Close: %v)", idx, len(locs), closeErr)
	}
	if after := w.snapshot(); !maps.EqualFunc(before, after, bytes.Equal) {
		t.Fatalf("walconf: the refused RefuseUncleanTail open changed the log files (storage format §15.7: refused without a write)")
	}
	var ute *wal.UncleanTailError
	if !errors.Is(err, wal.ErrUncleanTail) || !errors.As(err, &ute) {
		if loc.Offset == waltest.SegmentHeaderSize && errors.Is(err, wal.ErrSegmentGap) && !env.Config().AwaitsFix {
			// Known divergence (rmp #3730): damage to the first frame
			// of a segment is refused as missing segments, not as an unclean
			// tail. Checked strictly under GOGRAPH_TEST_AWAITSFIX=1.
			t.Logf("walconf: awaits fix: RefuseUncleanTail refused the damaged first frame of %s with %v, not wal.ErrUncleanTail (rmp #3730)", baseName(loc.Path), err)
			return
		}
		t.Fatalf("walconf: RefuseUncleanTail open of a corrupt log: %v, want a *wal.UncleanTailError wrapping wal.ErrUncleanTail", err)
	}
}

// snapshot returns the bytes of the control file and of every segment.
func (w *world) snapshot() map[string][]byte {
	w.t.Helper()
	out := map[string][]byte{}
	names, err := w.tg.FS.ReadDir(wal.SegmentDir(w.walPath))
	if err != nil {
		w.t.Fatalf("walconf: list segments: %v", err)
	}
	paths := make([]string, 0, 1+len(names))
	paths = append(paths, wal.ControlPath(w.walPath))
	for _, n := range names {
		paths = append(paths, wal.SegmentDir(w.walPath)+"/"+n)
	}
	for _, p := range paths {
		b, err := readAll(w.tg.LogFS, p)
		if err != nil {
			w.t.Fatalf("walconf: snapshot %s: %v", p, err)
		}
		out[p] = b
	}
	return out
}

// runFailStop injects a segment fsync failure and checks the fail-stop rule.
func runFailStop(t *testing.T, env *testfw.Env, newTarget Factory, v version) {
	r := env.Rand()
	w := newWorld(t, env, newTarget, v)
	wr := w.mustOpen(false)
	segDir := wal.SegmentDir(w.walPath) + "/"
	skip := r.IntN(6)
	env.AddNote(fmt.Sprintf("syncfault.skip=%d", skip))
	w.ffs.AddRule(faultfs.Rule{
		Ops:  faultfs.KindsOf(faultfs.KindSync),
		Path: func(p string) bool { return strings.HasPrefix(strings.ReplaceAll(p, `\`, "/"), segDir) },
		Skip: skip,
		Err:  syscall.EIO,
	})
	var appended [][]byte
	acked, failedAt := 0, -1
	var firstErr error
	var durableAtFailure int64
	step := func(i int, err error) {
		t.Helper()
		switch {
		case err != nil && failedAt < 0:
			failedAt, firstErr, durableAtFailure = i, err, wr.DurableOffset()
		case err == nil && failedAt >= 0:
			t.Fatalf("walconf: operation %d succeeded after the fsync failure at operation %d (%v): the writer did not fail-stop", i, failedAt, firstErr)
		}
	}
	for i := 0; i < 200 && (failedAt < 0 || i < failedAt+6); i++ {
		p := w.payload(r, drawBody(r, fmt.Appendf(nil, "fs%d:", i)))
		_, err := w.appendFrame(wr, p)
		step(i, err)
		if err == nil {
			appended = append(appended, p)
		}
		if r.IntN(2) == 0 || failedAt >= 0 {
			err := wr.Sync()
			step(i, err)
			if err == nil {
				acked = len(appended)
			}
		}
	}
	if failedAt < 0 {
		t.Fatalf("walconf: the injected segment fsync fault (skip %d) never failed an operation", skip)
	}
	if !errors.Is(firstErr, syscall.EIO) {
		t.Fatalf("walconf: the fail-stop error is %v, want the injected EIO", firstErr)
	}
	if wr.Poisoned() == nil {
		t.Fatalf("walconf: Poisoned() is nil after the fsync failure")
	}
	if err := wr.Close(); err == nil {
		t.Fatalf("walconf: Close of a poisoned writer returned nil, want the sticky error")
	}
	if w.tg.Crash != nil {
		w.tg = w.tg.Crash()
	}
	frames, tail := w.readFrames()
	if tail != nil && !errors.Is(tail, wal.ErrTornFrame) {
		t.Fatalf("walconf: after a fail-stop the log stops with %v", tail)
	}
	got := make([][]byte, len(frames))
	for i, f := range frames {
		got[i] = f.Payload
		// The suffix beyond the durable position at the failure is discarded
		// (Writer fail-stop rule); frames made durable before the failure by
		// a rollover fsync may survive although no Sync acknowledged them.
		if end := int64(f.Pos) + frameHeader + int64(len(f.Payload)); end > durableAtFailure { //nolint:gosec // G115: a log position is below 2^63.
			t.Fatalf("walconf: after a fail-stop frame %d ends at %d, beyond the durable position %d at the failure: the unsynced suffix was not discarded (%d acknowledged, %d appended)",
				i, end, durableAtFailure, acked, len(appended))
		}
	}
	w.checkPrefix("after a fail-stop", got, appended, acked)
	env.Logf("fail-stop: failed at op %d, durable %d, %d acknowledged, %d recovered, %d appended", failedAt, durableAtFailure, acked, len(got), len(appended))
}

// runGroupCommit appends from concurrent committers and requires every
// frame whose SyncGroup returned to survive.
func runGroupCommit(t *testing.T, env *testfw.Env, newTarget Factory, v version) {
	r := env.Rand()
	w := newWorld(t, env, newTarget, v)
	wr := w.mustOpen(false)
	var mu sync.Mutex
	appended := map[string]bool{}
	acked := map[string]bool{}
	worker := func(_ context.Context, g *stress.Goroutine) error {
		for i := range g.Ops {
			if g.Stopped() {
				return nil
			}
			body := drawBody(g.Rand, fmt.Appendf(nil, "gc%d-%d-%d:", g.Level, g.Index, i))
			if len(body) > maxMediumFrame {
				body = body[:maxMediumFrame]
			}
			var p []byte
			if v.v == wal.PagedVersion {
				var err error
				if p, err = wal.EncodeRecord(nil, &wal.Record{Type: wal.RecSys, TxID: g.Rand.Uint64() >> 1, Main: body}); err != nil {
					return err
				}
			} else {
				p = body
			}
			mu.Lock()
			appended[string(p)] = true
			mu.Unlock()
			wm, err := w.appendFrame(wr, p)
			if err != nil {
				return fmt.Errorf("append: %w", err)
			}
			if err := wr.SyncGroup(wm); err != nil {
				return fmt.Errorf("SyncGroup(%d): %w", wm, err)
			}
			mu.Lock()
			acked[string(p)] = true
			mu.Unlock()
		}
		return nil
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(r, groupOps), Levels: stress.Levels(env)})
	w.crashOrClose(wr, true)
	got, tail := w.readLog()
	seen := map[string]bool{}
	for i, p := range got {
		if !appended[string(p)] {
			t.Fatalf("walconf: recovered frame %d (%d bytes) was never appended", i, len(p))
		}
		if seen[string(p)] {
			t.Fatalf("walconf: recovered frame %d (%d bytes) appears twice", i, len(p))
		}
		seen[string(p)] = true
	}
	for p := range acked {
		if !seen[p] {
			t.Fatalf("walconf: a frame acknowledged by SyncGroup (%d bytes, tag %q) is missing from the log (%d of %d acknowledged recovered)",
				len(p), tagOf(p), len(seen), len(acked))
		}
	}
	if tail != nil && !errors.Is(tail, wal.ErrTornFrame) {
		t.Fatalf("walconf: after group commit the log stops with %v", tail)
	}
}

// tagOf returns the printable tag at the head of a group-commit payload.
func tagOf(p string) string {
	if i := strings.IndexByte(p, ':'); i >= 0 && i < 40 {
		j := strings.Index(p, "gc")
		if j >= 0 && j < i {
			return p[j:i]
		}
	}
	return ""
}

// runControl runs a truncating checkpoint and reads the control file back.
func runControl(t *testing.T, env *testfw.Env, newTarget Factory, v version) {
	r := env.Rand()
	w := newWorld(t, env, newTarget, v)
	var storeID uint64
	if v.v == wal.PagedVersion {
		storeID = r.Uint64() | 1
	}
	wr, err := w.open(w.ffs, false, storeID)
	if err != nil {
		t.Fatalf("walconf: open: %v", err)
	}
	frames := testfw.IntBetween(r, 4, 7)
	appended := make([][]byte, 0, frames)
	for range frames {
		p := w.payload(r, make([]byte, int(segSize)/2+r.IntN(4096)))
		if _, err := w.appendFrame(wr, p); err != nil {
			t.Fatalf("walconf: append: %v", err)
		}
		appended = append(appended, p)
		if err := wr.Sync(); err != nil {
			t.Fatalf("walconf: Sync: %v", err)
		}
	}
	redo := wr.DurableOffset()
	if v.v == wal.PagedVersion {
		if redo, err = wr.BeginCheckpoint(); err != nil {
			t.Fatalf("walconf: BeginCheckpoint: %v", err)
		}
	}
	if err := wr.MarkCheckpoint(redo); err != nil {
		t.Fatalf("walconf: MarkCheckpoint(%d): %v", redo, err)
	}
	reclaimed, err := wr.ReclaimSegments()
	if err != nil {
		t.Fatalf("walconf: ReclaimSegments: %v", err)
	}
	id := wr.StoreID()
	if err := wr.Close(); err != nil {
		t.Fatalf("walconf: Close: %v", err)
	}
	if w.tg.Crash != nil {
		w.tg = w.tg.Crash() // the control file and the reclaim are durable
	}
	ctl, ok, err := wal.ReadControlFS(w.tg.LogFS, w.walPath)
	if err != nil || !ok {
		t.Fatalf("walconf: ReadControlFS: ok=%v err=%v", ok, err)
	}
	wantVersion := wal.ControlVersion
	if v.v == wal.PagedVersion {
		wantVersion = wal.ControlVersionPaged
		if ctl.StoreID != storeID {
			t.Fatalf("walconf: control store id %#x, want the requested %#x", ctl.StoreID, storeID)
		}
	}
	switch {
	case ctl.StoreID != id || id == 0:
		t.Fatalf("walconf: control store id %#x, writer store id %#x", ctl.StoreID, id)
	case ctl.Version != wantVersion:
		t.Fatalf("walconf: control version %d, want %d", ctl.Version, wantVersion)
	case ctl.Flags&wal.ControlPrefixTruncated == 0:
		t.Fatalf("walconf: control flags %#x lack ControlPrefixTruncated after MarkCheckpoint", ctl.Flags)
	case ctl.CheckpointRedoPos != uint64(redo): //nolint:gosec // G115: a log position is non-negative.
		t.Fatalf("walconf: control redo position %d, want %d", ctl.CheckpointRedoPos, redo)
	case ctl.OldestRetainedPos > uint64(redo): //nolint:gosec // G115: a log position is non-negative.
		t.Fatalf("walconf: oldest retained position %d above the redo position %d", ctl.OldestRetainedPos, redo)
	}
	lg, err := wal.OpenLogFSWithOptions(w.tg.LogFS, w.walPath, wal.LogOptions{FrameVersion: v.v})
	if err != nil {
		t.Fatalf("walconf: OpenLogFS: %v", err)
	}
	defer func() {
		if err := lg.Close(); err != nil {
			t.Errorf("walconf: Log.Close: %v", err)
		}
	}()
	if lc, ok := lg.Control(); !ok || lc != ctl {
		t.Fatalf("walconf: Log.Control() = %+v (%v), ReadControlFS = %+v", lc, ok, ctl)
	}
	if lg.OldestRetainedPos() != int64(ctl.OldestRetainedPos) { //nolint:gosec // G115: a log position is below 2^63.
		t.Fatalf("walconf: Log.OldestRetainedPos %d, control %d", lg.OldestRetainedPos(), ctl.OldestRetainedPos)
	}
	var got [][]byte
	for f := range lg.Frames() {
		if f.Pos < ctl.OldestRetainedPos {
			t.Fatalf("walconf: frame at %d below the oldest retained position %d", f.Pos, ctl.OldestRetainedPos)
		}
		got = append(got, f.Payload)
	}
	if lg.TailError() != nil {
		t.Fatalf("walconf: the checkpointed log stops with %v", lg.TailError())
	}
	if len(got) == 0 || len(got) > len(appended) {
		t.Fatalf("walconf: the checkpointed log yields %d frames of %d appended", len(got), len(appended))
	}
	w.checkPrefix("after a truncating checkpoint", got, appended[len(appended)-len(got):], len(got))
	if reclaimed > 0 && len(got) == len(appended) {
		t.Fatalf("walconf: ReclaimSegments reclaimed %d bytes but every frame is still in the log", reclaimed)
	}
	env.Logf("control: redo %d, oldest retained %d, reclaimed %d bytes, %d of %d frames retained", redo, ctl.OldestRetainedPos, reclaimed, len(got), len(appended))
}
