package pagecache

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Integration tests of the page cache with a real paged WAL writer (sprint 382
// task 3479, proving tasks 3411 and 3412): PageLogger logs a full-page image
// exactly on a page's first modification after the redo point, and Pager
// write-back never writes a page before the WAL covering its page LSN is
// durable. Helpers carry the t3479 prefix so they cannot collide with the
// package's other test files.

// t3479Source is a FrameSource over a fixed free list (no eviction).
type t3479Source struct {
	mu   sync.Mutex
	ft   *FrameTable
	free []uint32
}

func (s *t3479Source) AcquireFree(context.Context) (uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.free) == 0 {
		return 0, ErrCacheExhausted
	}
	f := s.free[len(s.free)-1]
	s.free = s.free[:len(s.free)-1]
	if !s.ft.ExclusiveTryAcquire(f) {
		return 0, fmt.Errorf("free frame %d is latched", f)
	}
	return f, nil
}

func (s *t3479Source) ReleaseFree(f uint32) {
	s.mu.Lock()
	s.free = append(s.free, f)
	s.mu.Unlock()
}

// t3479File is a pagefile.File over an os.File that checks WAL-before-data at
// every page write: the page LSN in the bytes written must already be covered
// by the WAL's durable position.
type t3479File struct {
	*os.File
	w          *wal.Writer
	writes     atomic.Int64
	violations atomic.Int64
	first      atomic.Pointer[string]
}

func (f *t3479File) WriteAt(p []byte, off int64) (int, error) {
	f.writes.Add(1)
	if lsn, durable := binary.LittleEndian.Uint64(p[0:8]), f.w.DurablePos(); lsn > uint64(durable) {
		f.violations.Add(1)
		msg := fmt.Sprintf("page at offset %d written with page LSN %d while the WAL is durable to %d", off, lsn, durable)
		f.first.CompareAndSwap(nil, &msg)
	}
	return f.File.WriteAt(p, off)
}

// t3479NoGate is a WALGate that forces nothing: the negative control.
type t3479NoGate struct{}

func (t3479NoGate) EnsureDurable(uint64) error { return nil }

// t3479Env is a page cache of frames frames over one nodes data file, with a
// paged WAL writer and its PageLogger.
type t3479Env struct {
	arena  *Arena
	frames *FrameTable
	pager  *Pager
	log    *PageLogger
	w      *wal.Writer
	walDir string
	file   *t3479File
}

func t3479NewEnv(t *testing.T, frames uint32, gate func(*wal.Writer) WALGate) *t3479Env {
	t.Helper()
	dir := t.TempDir()
	walPath := filepath.Join(dir, "wal")
	w, err := wal.OpenWithOptions(walPath, wal.Options{FrameVersion: wal.PagedVersion, BufferBytes: wal.MinBufferBytes,
		SyncLatency: wal.NewSyncLatency(3479, 20*time.Microsecond, 200*time.Microsecond)})
	if err != nil {
		t.Fatalf("open paged WAL: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	arena, err := NewArena(int64(frames)*pagefile.PageSize, pagefile.PageSize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = arena.Close() })
	ft, err := NewFrameTable(frames, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ft.Close)
	pt, err := NewPageTable(int(pagefile.FileKindUndo)+1, nil)
	if err != nil {
		t.Fatal(err)
	}
	osf, err := os.OpenFile(filepath.Join(dir, "nodes.bin"), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	file := &t3479File{File: osf, w: w}
	t.Cleanup(func() { _ = osf.Close() })
	src := &t3479Source{ft: ft}
	for f := range frames {
		src.free = append(src.free, f)
	}
	pager, err := NewPager(&PagerConfig{Arena: arena, Frames: ft, Pages: pt, Source: src, WAL: gate(w),
		Files: map[pagefile.FileKind]pagefile.File{pagefile.FileKindNodes: file}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pager.Close() })
	pl, err := NewPageLogger(arena, ft, w)
	if err != nil {
		t.Fatal(err)
	}
	return &t3479Env{arena: arena, frames: ft, pager: pager, log: pl, w: w, walDir: walPath, file: file}
}

// change applies a logged change to frame f, whose exclusive latch the caller
// holds: an 8-byte value at offset 64, lower 72, upper PageSize (so the image
// hole is [72, PageSize)). It returns the record's LSN.
func (e *t3479Env) change(t testing.TB, buf *LogBuffer, c *wal.Credits, f uint32, v uint64, willInit bool) (int64, error) {
	e.log.BeginChange(f)
	e.arena.StoreWords(f, 8, []uint64{v})
	hdr := e.arena.Words(f)[3]
	e.arena.StoreWords(f, 3, []uint64{hdr&^0xFFFFFFFF | 72 | uint64(pagefile.PageSize)<<16})
	var o wal.OpBuffer
	if willInit {
		o.Init(1, 0, nil)
	}
	var vb [8]byte
	binary.LittleEndian.PutUint64(vb[:], v)
	o.Put(64, vb[:])
	o.Hdr(72, pagefile.PageSize, 0)
	ops, err := o.Bytes()
	if err != nil {
		t.Fatalf("ops: %v", err)
	}
	return e.log.LogWith(c, buf, &PageRecord{Type: wal.RecWrite, TxID: 1, Main: wal.AppendWriteMain(nil, wal.WriteMain{}),
		Changes: []PageChange{{Frame: f, Ops: ops, WillInit: willInit}}})
}

// t3479Blocks reads the paged log at walPath and returns, per record, its first
// block.
func t3479Blocks(t *testing.T, walPath string) []wal.BlockView {
	t.Helper()
	log, err := wal.OpenLogWithOptions(walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var out []wal.BlockView
	for fr := range log.Frames() {
		v, err := wal.DecodeRecord(bytes.Clone(fr.Payload))
		if err != nil {
			t.Fatal(err)
		}
		c := v.Blocks()
		b, _ := c.Next()
		out = append(out, b)
	}
	if err := log.TailError(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestT3479PageLoggerFPIOnFirstChangeAfterRedoPoint: the first change of a page
// after the redo point is logged as a full-page image with the free hole
// elided; the second is logged as ops; a checkpoint's BeginCheckpoint makes the
// next change an image again; a WILL_INIT change never carries one. Every
// change stamps the record's LSN as the page LSN.
func TestT3479PageLoggerFPIOnFirstChangeAfterRedoPoint(t *testing.T) {
	e := t3479NewEnv(t, 4, func(w *wal.Writer) WALGate { return w })
	ctx := context.Background()
	f, err := e.pager.NewPage(ctx, pagefile.FileKindNodes, 1)
	if err != nil {
		t.Fatal(err)
	}
	var buf LogBuffer
	want := make([]bool, 0, 5)
	want = append(want, true, false) // first change after the (fresh) redo point, then a second one
	for i := range 2 {
		lsn, err := e.change(t, &buf, nil, f, uint64(i)+1, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.arena.Words(f)[0]; got != uint64(lsn) {
			t.Fatalf("change %d: page LSN %d, want the record's LSN %d", i, got, lsn)
		}
	}
	if _, err := e.w.BeginCheckpoint(); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := e.change(t, &buf, nil, f, uint64(i)+10, false); err != nil {
			t.Fatal(err)
		}
	}
	want = append(want, true, false)
	if _, err := e.w.BeginCheckpoint(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.change(t, &buf, nil, f, 99, true); err != nil { // WILL_INIT after a redo point
		t.Fatal(err)
	}
	want = append(want, false)
	e.frames.ExclusiveRelease(f)
	if st := e.log.Stats(); st.Images != 2 || st.Bytes != 2*72 {
		t.Fatalf("FPI stats %+v, want 2 images of 72 bytes", st)
	}
	if err := e.w.Close(); err != nil {
		t.Fatal(err)
	}
	blocks := t3479Blocks(t, e.walDir)
	if len(blocks) != len(want) {
		t.Fatalf("%d records, want %d", len(blocks), len(want))
	}
	for i, b := range blocks {
		image := b.Flags&wal.BlockImage != 0
		if image != want[i] {
			t.Fatalf("record %d: image %v, want %v", i, image, want[i])
		}
		if image && (b.HoleOffset != 72 || int(b.HoleBytes) != pagefile.PageSize-72 || len(b.Ops) != 0) {
			t.Fatalf("record %d: image hole [%d,+%d) ops %d", i, b.HoleOffset, b.HoleBytes, len(b.Ops))
		}
		if !image && len(b.Ops) == 0 {
			t.Fatalf("record %d carries neither image nor ops", i)
		}
	}
}

// TestT3479WriteBackWaitsForWAL: 8 goroutines change pages through
// PageLogger.LogWith (credits taken before the latch) without ever syncing the
// WAL, while 2 goroutines write the dirty frames back. The instrumented data
// file sees no page whose LSN the WAL had not made durable; the negative
// control with a gate that forces nothing is caught by the same instrument.
func TestT3479WriteBackWaitsForWAL(t *testing.T) {
	t.Run("gate is the WAL writer", func(t *testing.T) {
		const (
			pages   = 16
			writers = 8
			iters   = 60
		)
		e := t3479NewEnv(t, pages, func(w *wal.Writer) WALGate { return w })
		ctx := context.Background()
		var frames [pages]uint32
		for i := range pages {
			f, err := e.pager.NewPage(ctx, pagefile.FileKindNodes, uint64(i)+1)
			if err != nil {
				t.Fatal(err)
			}
			frames[i] = f
			e.frames.ExclusiveRelease(f)
		}
		var (
			wg, wbWG sync.WaitGroup
			stop     atomic.Bool
			failure  atomic.Pointer[error]
		)
		fail := func(err error) { failure.CompareAndSwap(nil, &err) }
		for wi := range writers {
			wg.Go(func() {
				var buf LogBuffer
				var c wal.Credits
				for it := range iters {
					if err := e.w.AcquireCredits(ctx, &c, wal.MaxWriteRecordBytes+wal.PagedHeaderSize); err != nil {
						fail(err)
						return
					}
					f := frames[(wi*7+it)%pages]
					if err := e.frames.ExclusiveAcquire(ctx, f); err != nil {
						fail(err)
						return
					}
					_, err := e.change(t, &buf, &c, f, uint64(wi)<<32|uint64(it), false)
					e.frames.ExclusiveRelease(f)
					e.w.ReleaseCredits(&c)
					if err != nil {
						fail(err)
						return
					}
				}
			})
		}
		for range 2 {
			wbWG.Go(func() {
				for !stop.Load() {
					for _, f := range frames {
						if err := e.pager.WriteBack(ctx, f); err != nil {
							fail(err)
							return
						}
					}
				}
			})
		}
		wg.Wait()
		stop.Store(true)
		wbWG.Wait()
		for _, f := range frames { // the final dirty state goes out too
			if err := e.pager.WriteBack(ctx, f); err != nil {
				fail(err)
			}
		}
		if p := failure.Load(); p != nil {
			t.Fatal(*p)
		}
		if n := e.file.violations.Load(); n != 0 {
			t.Fatalf("%d page writes ahead of the WAL; first: %s", n, *e.file.first.Load())
		}
		if e.file.writes.Load() < pages || e.w.Stats().Syncs == 0 {
			t.Fatalf("%d page writes, %d WAL syncs: the gate was never exercised", e.file.writes.Load(), e.w.Stats().Syncs)
		}
		t.Logf("%d page writes, %d WAL syncs forced by write-back", e.file.writes.Load(), e.w.Stats().Syncs)
	})
	t.Run("negative control: no gate", func(t *testing.T) {
		e := t3479NewEnv(t, 2, func(*wal.Writer) WALGate { return t3479NoGate{} })
		ctx := context.Background()
		f, err := e.pager.NewPage(ctx, pagefile.FileKindNodes, 1)
		if err != nil {
			t.Fatal(err)
		}
		var buf LogBuffer
		if _, err := e.change(t, &buf, nil, f, 1, false); err != nil {
			t.Fatal(err)
		}
		e.frames.ExclusiveRelease(f)
		if err := e.pager.WriteBack(ctx, f); err != nil {
			t.Fatal(err)
		}
		if e.file.violations.Load() != 1 {
			t.Fatalf("the instrument missed a page written ahead of the WAL (%d violations)", e.file.violations.Load())
		}
	})
}
