package wal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
)

// Tests of the paged (WAL v5) Writer (sprint 382 tasks 3410, 3411, 3412, 3448;
// task 3479): v5 beside v4, control file v3 and the engine gate, the unclean
// tail refusal, torn tails, the WAL-before-data gate, the FPI horizon, the
// paged Truncate, credits, oversized frames, rollover, Close and poison.

// v5Path returns a fresh WAL base path.
func v5Path(t *testing.T) string { t.Helper(); return filepath.Join(t.TempDir(), "wal") }

// v5Open opens a paged writer at walPath with opts (FrameVersion forced to
// PagedVersion, the minimum buffer unless set) and closes it at cleanup.
func v5Open(t *testing.T, walPath string, opts Options) *Writer { //nolint:gocritic // hugeParam: once per open
	t.Helper()
	opts.FrameVersion = PagedVersion
	if opts.BufferBytes == 0 {
		opts.BufferBytes = MinBufferBytes
	}
	w, err := OpenWithOptions(walPath, opts)
	if err != nil {
		t.Fatalf("open paged writer: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// v5SysRecord returns an encoded SYS record whose body is the 8-byte id
// followed by pad zero bytes.
func v5SysRecord(tb testing.TB, id uint64, pad int) []byte {
	tb.Helper()
	body := make([]byte, 8+pad)
	binary.LittleEndian.PutUint64(body, id)
	b, err := EncodeRecord(nil, &Record{Type: RecSys, Main: AppendSysMain(nil, SysMetaSet, body)})
	if err != nil {
		tb.Fatalf("EncodeRecord: %v", err)
	}
	return b
}

// v5SysID returns the id of a v5SysRecord payload.
func v5SysID(tb testing.TB, payload []byte) uint64 {
	tb.Helper()
	v, err := DecodeRecord(payload)
	if err != nil {
		tb.Fatalf("DecodeRecord: %v", err)
	}
	_, body, err := DecodeSysMain(v.Main())
	if err != nil || len(body) < 8 {
		tb.Fatalf("DecodeSysMain: %v", err)
	}
	return binary.LittleEndian.Uint64(body)
}

// v5Frames reads the paged log at walPath and returns its frames and tail
// error.
func v5Frames(t *testing.T, walPath string) ([]Frame, error) {
	t.Helper()
	log, err := OpenLogWithOptions(walPath, LogOptions{FrameVersion: PagedVersion})
	if err != nil {
		t.Fatalf("OpenLogWithOptions: %v", err)
	}
	var out []Frame
	for f := range log.Frames() {
		f.Payload = bytes.Clone(f.Payload)
		out = append(out, f)
	}
	return out, log.TailError()
}

// v5CleanFrames is v5Frames failing on any tail error.
func v5CleanFrames(t *testing.T, walPath string) []Frame {
	t.Helper()
	fr, err := v5Frames(t, walPath)
	if err != nil {
		t.Fatalf("the paged log does not read clean: %v", err)
	}
	return fr
}

func TestV5Writer_OptionsValidation(t *testing.T) {
	tests := []struct {
		name string
		opts Options
	}{
		{"frame version 3", Options{FrameVersion: 3}},
		{"frame version 7", Options{FrameVersion: PagedVersion + 1}},
		{"buffer on a v4 writer", Options{BufferBytes: MinBufferBytes}},
		{"store id on a v4 writer", Options{StoreID: 7}},
		{"buffer below the minimum", Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes - 1}},
		{"buffer above the maximum", Options{FrameVersion: PagedVersion, BufferBytes: MaxBufferBytes + 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := v5Path(t)
			w, err := OpenWithOptions(p, tc.opts)
			if err == nil {
				_ = w.Close()
				t.Fatal("open accepted an invalid option")
			}
			if _, statErr := os.Stat(ControlPath(p)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("a refused open left a control file: %v", statErr)
			}
		})
	}
}

// TestV5Writer_NotPagedRefusals: a current-engine writer refuses every v5-only
// method with ErrNotPaged, and its frames stay version 4.
func TestV5Writer_NotPagedRefusals(t *testing.T) {
	w, err := Open(v5Path(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	rec := v5SysRecord(t, 1, 0)
	checks := map[string]error{}
	_, checks["AppendRecord"] = w.AppendRecord(rec)
	_, checks["AppendRecordRun"] = w.AppendRecordRun(func(func([]byte) (int64, error)) error { return nil })
	_, checks["AppendRecordFPI"] = w.AppendRecordFPI(func(int64) ([]byte, error) { return rec, nil })
	_, checks["BeginCheckpoint"] = w.BeginCheckpoint()
	checks["AcquireCredits"] = w.AcquireCredits(context.Background(), &Credits{}, 1)
	checks["SetCheckpointHook"] = w.SetCheckpointHook(func() error { return nil })
	for name, err := range checks {
		if !errors.Is(err, ErrNotPaged) {
			t.Errorf("%s on a v4 writer: %v, want ErrNotPaged", name, err)
		}
	}
	if w.FrameVersion() != CurrentVersion || w.ControlVersion() != ControlVersion {
		t.Fatalf("v4 writer reports frame version %d control %d", w.FrameVersion(), w.ControlVersion())
	}
}

// TestV5Writer_AppendRecordLSNAndReadBack: the LSN of a record is the position
// after its frame; frames are contiguous v5 frames that read back exactly, and
// DurablePos covers an LSN only after a sync.
func TestV5Writer_AppendRecordLSNAndReadBack(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{})
	if w.FrameVersion() != PagedVersion || w.ControlVersion() != ControlVersionPaged {
		t.Fatalf("paged writer reports frame version %d control %d", w.FrameVersion(), w.ControlVersion())
	}
	start := w.InsertPos()
	lsns := make([]int64, 0, 20)
	recs := make([][]byte, 0, 20)
	for i := range 20 {
		rec := v5SysRecord(t, uint64(i), i*13)
		lsn, err := w.AppendRecord(rec)
		if err != nil {
			t.Fatalf("AppendRecord %d: %v", i, err)
		}
		want := start + int64(PagedHeaderSize+len(rec))
		if len(lsns) > 0 {
			want = lsns[len(lsns)-1] + int64(PagedHeaderSize+len(rec))
		}
		if lsn != want || w.InsertPos() != lsn {
			t.Fatalf("record %d: LSN %d insert pos %d, want %d", i, lsn, w.InsertPos(), want)
		}
		lsns, recs = append(lsns, lsn), append(recs, rec)
	}
	if w.DurablePos() >= lsns[0] {
		t.Fatalf("DurablePos %d covers an unsynced record ending at %d", w.DurablePos(), lsns[0])
	}
	if err := w.SyncGroup(lsns[9]); err != nil {
		t.Fatalf("SyncGroup: %v", err)
	}
	if w.DurablePos() < lsns[9] || w.DurableOffset() != w.DurablePos() {
		t.Fatalf("after SyncGroup(%d): DurablePos %d DurableOffset %d", lsns[9], w.DurablePos(), w.DurableOffset())
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	frames := v5CleanFrames(t, p)
	if len(frames) != len(recs) {
		t.Fatalf("read %d frames, want %d", len(frames), len(recs))
	}
	for i, f := range frames {
		if f.Version != PagedVersion || !bytes.Equal(f.Payload, recs[i]) || int64(f.Pos)+int64(PagedHeaderSize+len(recs[i])) != lsns[i] {
			t.Fatalf("frame %d: version %d pos %d, payload equal %v", i, f.Version, f.Pos, bytes.Equal(f.Payload, recs[i]))
		}
	}
}

// TestV5Writer_EngineGate: control file v3 marks a paged store; each engine
// refuses the other's store, writer and reader alike, and a paged writer never
// adopts a legacy single-file log.
func TestV5Writer_EngineGate(t *testing.T) {
	t.Run("paged store refused by the current engine", func(t *testing.T) {
		p := v5Path(t)
		w := v5Open(t, p, Options{})
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		c, ok, err := readControl(osLogFS{}, p)
		if err != nil || !ok || c.Version != ControlVersionPaged {
			t.Fatalf("control file: version %d ok %v err %v", c.Version, ok, err)
		}
		if w4, err := Open(p); !errors.Is(err, ErrEngineMismatch) {
			if err == nil {
				_ = w4.Close()
			}
			t.Fatalf("v4 Open of a paged store: %v, want ErrEngineMismatch", err)
		}
		if _, err := OpenLog(p); !errors.Is(err, ErrEngineMismatch) {
			t.Fatalf("v4 OpenLog of a paged store: %v, want ErrEngineMismatch", err)
		}
	})
	t.Run("current store refused by the paged engine", func(t *testing.T) {
		p := v5Path(t)
		w4, err := Open(p)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := w4.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if w, err := OpenWithOptions(p, Options{FrameVersion: PagedVersion}); !errors.Is(err, ErrEngineMismatch) {
			if err == nil {
				_ = w.Close()
			}
			t.Fatalf("paged open of a v4 store: %v, want ErrEngineMismatch", err)
		}
		if _, err := OpenLogWithOptions(p, LogOptions{FrameVersion: PagedVersion}); !errors.Is(err, ErrEngineMismatch) {
			t.Fatalf("paged OpenLog of a v4 store: %v, want ErrEngineMismatch", err)
		}
	})
	t.Run("legacy single-file log not migrated", func(t *testing.T) {
		p := v5Path(t)
		if err := os.WriteFile(p, []byte("legacy v1 bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if w, err := OpenWithOptions(p, Options{FrameVersion: PagedVersion}); !errors.Is(err, ErrUnsupportedVersion) {
			if err == nil {
				_ = w.Close()
			}
			t.Fatalf("paged open over a legacy log: %v, want ErrUnsupportedVersion", err)
		}
		if _, err := os.Stat(ControlPath(p)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused migration left a control file: %v", err)
		}
	})
	t.Run("store id pinned", func(t *testing.T) {
		p := v5Path(t)
		w := v5Open(t, p, Options{StoreID: 0xFEED})
		if w.StoreID() != 0xFEED {
			t.Fatalf("StoreID %#x, want 0xFEED", w.StoreID())
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if w2, err := OpenWithOptions(p, Options{FrameVersion: PagedVersion, StoreID: 0xBEEF}); !errors.Is(err, ErrForeignStore) {
			if err == nil {
				_ = w2.Close()
			}
			t.Fatalf("reopen with another store id: %v, want ErrForeignStore", err)
		}
		w3 := v5Open(t, p, Options{})
		if w3.StoreID() != 0xFEED {
			t.Fatalf("reopen without an id: StoreID %#x", w3.StoreID())
		}
	})
}

// v5WriteRecords opens a paged log at p, appends n records, closes it and
// returns their LSNs.
func v5WriteRecords(t *testing.T, p string, n int) []int64 {
	t.Helper()
	w := v5Open(t, p, Options{})
	lsns := make([]int64, 0, n)
	for i := range n {
		lsn, err := w.AppendRecord(v5SysRecord(t, uint64(i), 40))
		if err != nil {
			t.Fatalf("AppendRecord: %v", err)
		}
		lsns = append(lsns, lsn)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return lsns
}

// TestV5Writer_TornTailDiscarded: a final frame torn at any byte is discarded
// at open, also under RefuseUncleanTail, and appending resumes at the end of
// the last whole frame with a valid prev-link.
func TestV5Writer_TornTailDiscarded(t *testing.T) {
	frameLen := PagedHeaderSize + len(v5SysRecord(t, 0, 40))
	for _, cut := range []int{1, PagedHeaderSize - 1, PagedHeaderSize, frameLen - 1} {
		t.Run("", func(t *testing.T) {
			p := v5Path(t)
			lsns := v5WriteRecords(t, p, 3)
			seg := tailSegment(t, p)
			fi, err := os.Stat(seg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(seg, fi.Size()-int64(cut)); err != nil {
				t.Fatal(err)
			}
			if _, err := v5Frames(t, p); !errors.Is(err, ErrTornFrame) {
				t.Fatalf("torn tail reads as %v, want ErrTornFrame", err)
			}
			w := v5Open(t, p, Options{RefuseUncleanTail: true})
			if w.InsertPos() != lsns[1] {
				t.Fatalf("insert pos %d after discarding the torn frame, want %d", w.InsertPos(), lsns[1])
			}
			if _, err := w.AppendRecord(v5SysRecord(t, 99, 0)); err != nil {
				t.Fatalf("AppendRecord: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			frames := v5CleanFrames(t, p)
			if len(frames) != 3 || v5SysID(t, frames[2].Payload) != 99 {
				t.Fatalf("after the torn tail: %d frames", len(frames))
			}
		})
	}
}

// TestV5Writer_RefuseUncleanTail: a log that stops at corruption (a CRC
// mismatch before the last frame, or a frame of another version) is refused
// with *UncleanTailError, and the refused open changes no segment byte.
func TestV5Writer_RefuseUncleanTail(t *testing.T) {
	tests := []struct {
		name   string
		damage func(t *testing.T, seg []byte, frameLen int) []byte
		cause  error
	}{
		{"CRC mismatch in a middle frame", func(_ *testing.T, seg []byte, frameLen int) []byte {
			seg[segHeaderSize+frameLen+PagedHeaderSize+20] ^= 0x01
			return seg
		}, ErrCRCMismatch},
		{"a v4 frame in a paged log", func(t *testing.T, seg []byte, frameLen int) []byte {
			binary.LittleEndian.PutUint16(seg[segHeaderSize+frameLen+4:], CurrentVersion)
			return seg
		}, ErrHeaderCRC},
		{"a middle frame's length over-declared past EOF", func(_ *testing.T, seg []byte, frameLen int) []byte {
			// The header has a checksum: the wrong length is not believed.
			binary.LittleEndian.PutUint32(seg[segHeaderSize+frameLen+8:], 1<<20)
			return seg
		}, ErrHeaderCRC},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := v5Path(t)
			v5WriteRecords(t, p, 3)
			segPath := tailSegment(t, p)
			raw, err := os.ReadFile(segPath) //nolint:gosec // test path under t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			damaged := tc.damage(t, raw, PagedHeaderSize+len(v5SysRecord(t, 0, 40)))
			if err := os.WriteFile(segPath, damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			before := slices.Clone(damaged)
			segsBefore := segmentPaths(t, p)
			w, err := OpenWithOptions(p, Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes, RefuseUncleanTail: true})
			if err == nil {
				_ = w.Close()
				t.Fatal("open accepted an unclean tail")
			}
			var ute *UncleanTailError
			if !errors.As(err, &ute) || !errors.Is(err, ErrUncleanTail) || !errors.Is(err, tc.cause) || !errors.As(err, new(*LogDamageError)) {
				t.Fatalf("open error %v, want *UncleanTailError wrapping %v", err, tc.cause)
			}
			after, err := os.ReadFile(segPath) //nolint:gosec // test path under t.TempDir
			if err != nil || !bytes.Equal(after, before) || !slices.Equal(segmentPaths(t, p), segsBefore) {
				t.Fatalf("the refused open changed the segments (err %v)", err)
			}
		})
	}
}

// TestV5Writer_EnsureDurable is the WAL side of WAL-before-data: EnsureDurable
// returns only once DurablePos covers the LSN, takes no I/O for a durable LSN,
// and refuses a position no append produced.
func TestV5Writer_EnsureDurable(t *testing.T) {
	w := v5Open(t, v5Path(t), Options{})
	if err := w.EnsureDurable(0); err != nil {
		t.Fatalf("EnsureDurable(0): %v", err)
	}
	lsn, err := w.AppendRecord(v5SysRecord(t, 1, 100))
	if err != nil {
		t.Fatalf("AppendRecord: %v", err)
	}
	syncs := w.Stats().Syncs
	if w.DurablePos() >= lsn {
		t.Fatal("record durable before any sync")
	}
	if err := w.EnsureDurable(uint64(lsn)); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}
	if w.DurablePos() < lsn || w.Stats().Syncs != syncs+1 {
		t.Fatalf("after EnsureDurable(%d): DurablePos %d, syncs %d→%d", lsn, w.DurablePos(), syncs, w.Stats().Syncs)
	}
	if err := w.EnsureDurable(uint64(lsn)); err != nil || w.Stats().Syncs != syncs+1 {
		t.Fatalf("EnsureDurable of a durable LSN: %v, syncs %d (fast path must not fsync)", err, w.Stats().Syncs)
	}
	for _, beyond := range []uint64{uint64(lsn) + 1, math.MaxInt64, math.MaxUint64} {
		if err := w.EnsureDurable(beyond); !errors.Is(err, ErrLSNBeyondLog) {
			t.Fatalf("EnsureDurable(%d): %v, want ErrLSNBeyondLog", beyond, err)
		}
	}
	if err := w.SyncGroup(lsn + 1); !errors.Is(err, ErrLSNBeyondLog) {
		t.Fatalf("SyncGroup beyond the log: %v, want ErrLSNBeyondLog", err)
	}
}

// TestV5Writer_FPIHorizon: BeginCheckpoint sets the horizon to the insert
// position; MarkCheckpoint refuses a redo position above it; the horizon never
// decreases and is restored from the control file at reopen.
func TestV5Writer_FPIHorizon(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{})
	if w.FPIHorizon() != 0 || !NeedsImage(0, w.FPIHorizon()) {
		t.Fatalf("fresh log: horizon %d", w.FPIHorizon())
	}
	lsn1, _ := w.AppendRecord(v5SysRecord(t, 1, 0))
	p0, err := w.BeginCheckpoint()
	if err != nil || p0 != lsn1 || w.FPIHorizon() != p0 {
		t.Fatalf("BeginCheckpoint = %d, %v; insert %d horizon %d", p0, err, lsn1, w.FPIHorizon())
	}
	if !NeedsImage(uint64(lsn1), p0) || NeedsImage(uint64(p0)+1, p0) || NeedsImage(0, -1) {
		t.Fatal("NeedsImage disagrees with page LSN ≤ horizon")
	}
	lsn2, _ := w.AppendRecord(v5SysRecord(t, 2, 0))
	if err := w.SyncGroup(lsn2); err != nil {
		t.Fatalf("SyncGroup: %v", err)
	}
	if err := w.MarkCheckpoint(lsn2, lsn2); !errors.Is(err, ErrRedoAboveHorizon) {
		t.Fatalf("MarkCheckpoint above the horizon: %v, want ErrRedoAboveHorizon", err)
	}
	if err := w.MarkCheckpoint(p0, p0); err != nil {
		t.Fatalf("MarkCheckpoint(P0): %v", err)
	}
	if again, err := w.BeginCheckpoint(); err != nil || again != lsn2 || w.FPIHorizon() != lsn2 {
		t.Fatalf("second BeginCheckpoint = %d, %v; horizon %d", again, err, w.FPIHorizon())
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := w.BeginCheckpoint(); !errors.Is(err, ErrWriterClosed) {
		t.Fatalf("BeginCheckpoint after Close: %v", err)
	}
	w2 := v5Open(t, p, Options{})
	if w2.FPIHorizon() != p0 {
		t.Fatalf("reopened horizon %d, want the control file's redo position %d", w2.FPIHorizon(), p0)
	}
}

// TestV5Writer_AppendRecordFPIRecheck forces the interleaving the re-check
// exists for: a checkpoint begins after build decided against the old horizon
// and before the reservation. The record appended must be the one rebuilt for
// the new horizon (an image), never the stale one.
func TestV5Writer_AppendRecordFPIRecheck(t *testing.T) {
	w := v5Open(t, v5Path(t), Options{})
	pageLSN, err := w.AppendRecord(v5SysRecord(t, 1, 0)) // the page's last change, before P0
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.BeginCheckpoint(); err != nil { // horizon = pageLSN: next change needs an image
		t.Fatal(err)
	}
	if _, err := w.AppendRecord(v5SysRecord(t, 2, 0)); err != nil { // log moves on
		t.Fatal(err)
	}
	pageLSN, err = w.AppendRecord(v5SysRecord(t, 3, 0)) // the page changed after P0, so no image needed now
	if err != nil {
		t.Fatal(err)
	}
	var horizons []int64
	var p1 int64
	build := func(h int64) ([]byte, error) {
		horizons = append(horizons, h)
		if len(horizons) == 1 {
			// A checkpoint begins between the decision and the reservation.
			done := make(chan error)
			go func() { var e error; p1, e = w.BeginCheckpoint(); done <- e }()
			if err := <-done; err != nil {
				return nil, err
			}
		}
		blk := Block{FileKind: 1, PageNo: 7}
		if NeedsImage(uint64(pageLSN), h) {
			blk.Image, blk.HoleOffset, blk.HoleBytes = v5Image(4, 64, PageSize-64), 64, PageSize-64
		} else {
			var o OpBuffer
			o.Put(64, []byte{1})
			blk.Ops, _ = o.Bytes()
		}
		return EncodeRecord(nil, &Record{Type: RecWrite, TxID: 1, Blocks: []Block{blk}, Main: AppendWriteMain(nil, WriteMain{})})
	}
	lsn, err := w.AppendRecordFPI(build)
	if err != nil {
		t.Fatalf("AppendRecordFPI: %v", err)
	}
	if len(horizons) != 2 || horizons[1] != p1 || horizons[0] == p1 {
		t.Fatalf("build saw horizons %v, want [old, %d]", horizons, p1)
	}
	if err := w.SyncGroup(lsn); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	frames := v5CleanFrames(t, w.path)
	v, err := DecodeRecord(frames[len(frames)-1].Payload)
	if err != nil {
		t.Fatal(err)
	}
	c := v.Blocks()
	if b, _ := c.Next(); b.Flags&BlockImage == 0 {
		t.Fatal("the appended record carries the stale no-image decision")
	}

	// A build error is returned unchanged and nothing is appended.
	w2 := v5Open(t, v5Path(t), Options{})
	before := w2.InsertPos()
	boom := errors.New("boom")
	if _, err := w2.AppendRecordFPI(func(int64) ([]byte, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Fatalf("build error came back as %v", err)
	}
	if w2.InsertPos() != before {
		t.Fatal("a failed build appended a frame")
	}
}

// TestV5Writer_TruncateRunsCheckpointHook: a paged Truncate never truncates by
// itself; it runs the checkpoint hook and reports the released bytes, and
// with no hook it fails touching nothing.
func TestV5Writer_TruncateRunsCheckpointHook(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{SegmentSize: MinSegmentSize})
	var last int64
	for i := range 40 { // ~2.6 MiB over 1 MiB segments
		lsn, err := w.AppendRecord(v5SysRecord(t, uint64(i), 64<<10))
		if err != nil {
			t.Fatal(err)
		}
		last = lsn
	}
	if err := w.SyncGroup(last); err != nil {
		t.Fatal(err)
	}
	w.prepWG.Wait() // the next segment, made ready in the background, counts too
	segs := len(segmentPaths(t, p))
	if _, err := w.Truncate(); !errors.Is(err, ErrNoCheckpointHook) || len(segmentPaths(t, p)) != segs {
		t.Fatalf("Truncate without a hook: %v, segments %d→%d", err, segs, len(segmentPaths(t, p)))
	}
	boom := errors.New("checkpoint failed")
	if err := w.SetCheckpointHook(func() error { return boom }); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Truncate(); !errors.Is(err, boom) {
		t.Fatalf("Truncate with a failing hook: %v", err)
	}
	if err := w.SetCheckpointHook(func() error {
		p0, err := w.BeginCheckpoint()
		if err != nil {
			return err
		}
		lsn, err := w.AppendRecord(mustCheckpointRecord(t, p0))
		if err != nil {
			return err
		}
		if err := w.SyncGroup(lsn); err != nil {
			return err
		}
		if err := w.MarkCheckpoint(p0, p0); err != nil {
			return err
		}
		_, err = w.ReclaimSegments()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	released, err := w.Truncate()
	if err != nil || released <= 0 {
		t.Fatalf("Truncate = %d, %v; want released bytes", released, err)
	}
	if len(segmentPaths(t, p)) >= segs {
		t.Fatalf("no segment reclaimed: %d → %d", segs, len(segmentPaths(t, p)))
	}
	if err := w.SetCheckpointHook(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Truncate(); !errors.Is(err, ErrNoCheckpointHook) {
		t.Fatalf("Truncate after clearing the hook: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	frames := v5CleanFrames(t, p)
	v, err := DecodeRecord(frames[len(frames)-1].Payload)
	if err != nil || v.Type() != RecCheckpoint {
		t.Fatalf("the log does not end with the CHECKPOINT record: %v", err)
	}
}

// mustCheckpointRecord encodes a CHECKPOINT record with redo LSN p0.
func mustCheckpointRecord(tb testing.TB, p0 int64) []byte {
	tb.Helper()
	main, err := AppendCheckpointMain(nil, &CheckpointMain{RedoLSN: uint64(p0), StreamHighWater: []uint64{1}})
	if err != nil {
		tb.Fatal(err)
	}
	b, err := EncodeRecord(nil, &Record{Type: RecCheckpoint, Main: main})
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// TestV5Writer_Credits: pre-acquired credits are consumed by the append they
// cover, returned on release, capped at half the buffer per Credits and across
// holders, and a waiter honours its context.
func TestV5Writer_Credits(t *testing.T) {
	w := v5Open(t, v5Path(t), Options{})
	half := MinBufferBytes / 2
	ctx := context.Background()
	var c Credits
	if err := w.AcquireCredits(ctx, &c, half+1); !errors.Is(err, ErrCreditsTooLarge) || c.Bytes() != 0 {
		t.Fatalf("over-cap request: %v, held %d", err, c.Bytes())
	}
	if err := w.AcquireCredits(ctx, &c, 1<<20); err != nil {
		t.Fatal(err)
	}
	rec := v5SysRecord(t, 1, 1000)
	if _, err := w.AppendRecordFPIWith(&c, func(int64) ([]byte, error) { return rec, nil }); err != nil {
		t.Fatal(err)
	}
	if want := int64(1<<20 - PagedHeaderSize - len(rec)); c.Bytes() != want {
		t.Fatalf("credits after one append %d, want %d", c.Bytes(), want)
	}
	// A second holder cannot take more than the cap leaves.
	var other Credits
	tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := w.AcquireCredits(tctx, &other, half-c.Bytes()+1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire past the shared cap: %v, want DeadlineExceeded", err)
	}
	w.ReleaseCredits(&c)
	if c.Bytes() != 0 {
		t.Fatal("ReleaseCredits left credits")
	}
	if err := w.AcquireCredits(ctx, &other, half); err != nil {
		t.Fatalf("the cap is free again after release: %v", err)
	}
	w.ReleaseCredits(&other)
	w.ReleaseCredits(&other) // empty: no-op
}

// TestV5Writer_DirectFrames: frames over half the buffer bypass it, interleave
// in order with buffered frames, and read back whole.
func TestV5Writer_DirectFrames(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{})
	sizes := []int{100, int(MinBufferBytes/2) + 1, 200, int(MinBufferBytes), 300}
	for i, n := range sizes {
		if _, err := w.AppendRecord(v5SysRecord(t, uint64(i), n)); err != nil {
			t.Fatalf("append %d (%d bytes): %v", i, n, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	frames := v5CleanFrames(t, p)
	if len(frames) != len(sizes) {
		t.Fatalf("read %d frames, want %d", len(frames), len(sizes))
	}
	for i, f := range frames {
		if v5SysID(t, f.Payload) != uint64(i) || len(f.Payload) != len(v5SysRecord(t, 0, sizes[i])) {
			t.Fatalf("frame %d out of order or resized", i)
		}
	}
}

// TestV5Writer_RolloverAndClose: appends over 1 MiB segments roll over at
// planned boundaries without a sync between them; Close writes and fsyncs every
// reserved frame; every method after Close fails with ErrWriterClosed.
func TestV5Writer_RolloverAndClose(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{SegmentSize: MinSegmentSize})
	const n = 300
	for i := range n {
		if _, err := w.AppendRecord(v5SysRecord(t, uint64(i), 10<<10)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	frames := v5CleanFrames(t, p)
	if len(frames) != n {
		t.Fatalf("read %d frames, want %d", len(frames), n)
	}
	for i, f := range frames {
		if v5SysID(t, f.Payload) != uint64(i) {
			t.Fatalf("frame %d holds id %d", i, v5SysID(t, f.Payload))
		}
	}
	if segs := segmentPaths(t, p); len(segs) < 3 {
		t.Fatalf("%d segments for ~3 MiB of 1 MiB segments", len(segs))
	}
	rec := v5SysRecord(t, 0, 0)
	if _, err := w.AppendRecord(rec); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("AppendRecord after Close: %v", err)
	}
	if err := w.AcquireCredits(context.Background(), &Credits{}, 1); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("AcquireCredits after Close: %v", err)
	}
	if err := w.SyncGroup(w.InsertPos()); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("SyncGroup after Close: %v", err)
	}
	if err := w.SyncBuffered(); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("SyncBuffered after Close: %v", err)
	}
	if _, err := w.Truncate(); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("Truncate after Close: %v", err)
	}
	if err := w.Close(); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("second Close: %v", err)
	}
}

// TestV5Writer_PoisonFailStop: a failed segment write or fsync poisons a paged
// writer: the commit that met it fails with ErrDurabilityFailed, every later
// append and sync returns the sticky error, and the log keeps exactly the
// frames acknowledged before the failure.
func TestV5Writer_PoisonFailStop(t *testing.T) {
	for _, kind := range []testfs.OpKind{testfs.OpWrite, testfs.OpSync} {
		t.Run(kind.String(), func(t *testing.T) {
			p := v5Path(t)
			fsys := testfs.NewFS(testfs.FSOptions{})
			t.Cleanup(func() { _ = fsys.Close() })
			w, err := OpenFSWithOptions(errorWALFS{fsys}, p, Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes})
			if err != nil {
				t.Fatal(err)
			}
			acked, err := w.AppendRecord(v5SysRecord(t, 1, 10))
			if err != nil {
				t.Fatal(err)
			}
			if err := w.SyncGroup(acked); err != nil {
				t.Fatal(err)
			}
			fsys.Arm(testfs.Rule{Ops: testfs.Ops(kind), Path: testfs.PathBase("*.wal"), Err: testfs.ErrInjected, Times: 1})
			lost, err := w.AppendRecord(v5SysRecord(t, 2, 10))
			if err != nil {
				t.Fatal(err)
			}
			if err := w.SyncGroup(lost); !errors.Is(err, ErrDurabilityFailed) || !errors.Is(err, testfs.ErrInjected) {
				t.Fatalf("SyncGroup over the fault: %v", err)
			}
			sticky := w.Poisoned()
			if sticky == nil {
				t.Fatal("writer not poisoned")
			}
			if _, err := w.AppendRecord(v5SysRecord(t, 3, 10)); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("append after poison: %v", err)
			}
			if err := w.SyncBuffered(); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("SyncBuffered after poison: %v", err)
			}
			if err := w.EnsureDurable(uint64(lost)); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("EnsureDurable after poison: %v", err)
			}
			if err := w.EnsureDurable(uint64(acked)); err != nil {
				t.Fatalf("EnsureDurable of a durable LSN after poison: %v", err)
			}
			if _, err := w.BeginCheckpoint(); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("BeginCheckpoint after poison: %v", err)
			}
			if err := w.Close(); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("Close of a poisoned writer: %v", err)
			}
			frames := v5CleanFrames(t, p)
			if len(frames) != 1 || v5SysID(t, frames[0].Payload) != 1 {
				t.Fatalf("log holds %d frames, want exactly the acknowledged one", len(frames))
			}
		})
	}
}

// TestV5Writer_ReopenContinues: a paged log reopened after rollovers and after
// a paged Truncate resumes at its end, its first new frame linked to the last
// old one, the FPI horizon restored, over three sessions.
func TestV5Writer_ReopenContinues(t *testing.T) {
	p := v5Path(t)
	want := make([]uint64, 0, 3*150)
	var redo int64
	for session := range 3 {
		w := v5Open(t, p, Options{SegmentSize: MinSegmentSize})
		if w.FPIHorizon() != redo {
			t.Fatalf("session %d: horizon %d, want %d", session, w.FPIHorizon(), redo)
		}
		for i := range 150 {
			id := uint64(session)<<32 | uint64(i)
			if _, err := w.AppendRecord(v5SysRecord(t, id, 10<<10)); err != nil {
				t.Fatal(err)
			}
			want = append(want, id)
		}
		if session == 1 { // a checkpoint releases the first sessions' segments
			p0, err := w.BeginCheckpoint()
			if err != nil {
				t.Fatal(err)
			}
			if err := w.SyncGroup(p0); err != nil {
				t.Fatal(err)
			}
			if err := w.MarkCheckpoint(p0, p0); err != nil {
				t.Fatal(err)
			}
			if _, err := w.ReclaimSegments(); err != nil {
				t.Fatal(err)
			}
			redo = p0
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	frames := v5CleanFrames(t, p)
	// The log now starts at the segment holding the redo point: a suffix of
	// what was written, ending with every frame of the last session.
	if len(frames) < 150 || len(frames) > len(want) {
		t.Fatalf("read %d frames of %d written", len(frames), len(want))
	}
	tail := want[len(want)-len(frames):]
	for i, f := range frames {
		if got := v5SysID(t, f.Payload); got != tail[i] {
			t.Fatalf("frame %d holds %#x, want %#x", i, got, tail[i])
		}
	}
	if int64(frames[0].Pos) > redo {
		t.Fatalf("the log starts at %d, above its redo point %d", frames[0].Pos, redo)
	}
}
