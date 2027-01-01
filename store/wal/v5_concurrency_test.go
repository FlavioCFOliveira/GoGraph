package wal

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// Concurrency tests of the paged (WAL v5) Writer under -race (sprint 382 task
// 3479; 3411 C6 lock-free append path, 3412 FPI horizon): many appenders with
// checkpoints, syncs and rollover racing; the FPI invariant over ≥ 1000
// redo-point advances; credits under contention without deadlock; Close and
// poison with appends in flight. Fsyncs carry a seeded latency so races in the
// fsync window stay reachable on a RAM drive.

// v5Latency returns the seeded fsync latency of the concurrency tests.
func v5Latency() *SyncLatency { return NewSyncLatency(3479, 20*time.Microsecond, 200*time.Microsecond) }

// v5Watchdog fails the test with every goroutine's stack when done is not
// closed within d: a deadlock must fail, never hang the suite.
func v5Watchdog(t *testing.T, d time.Duration, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(d):
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("no progress within %v (deadlock?):\n%s", d, buf)
	}
}

// v5Levels are the goroutine counts of the short-layer concurrency tests; 256
// and 1024 run under the soak layer (TestV5Concurrent_AppendersSoak).
var v5Levels = []int{1, 8, 64}

// TestV5Concurrent_AppendersCheckpointsRollover: G goroutines append records
// (plain, credited and as runs; at G ≤ 8 also frames that bypass the buffer),
// sync and gate on EnsureDurable, while a checkpointer advances the FPI
// horizon, over 1 MiB segments and a 4 MiB buffer (~2 MiB of records, so the
// log rolls over). Every acknowledged append reads back exactly once, each
// goroutine's records in its order, in a log whose positions and prev-links
// are intact. The "reclaim" variant runs the whole checkpoint protocol
// (MarkCheckpoint, ReclaimSegments) concurrently; the log then keeps, per
// goroutine, a gap-free suffix of its records ending at its last one.
func TestV5Concurrent_AppendersCheckpointsRollover(t *testing.T) {
	for _, g := range v5Levels {
		t.Run(fmt.Sprintf("G%d", g), func(t *testing.T) { v5RunAppenders(t, g, max(8, 512/g), false) })
	}
	t.Run("G8 reclaim", func(t *testing.T) { v5RunAppenders(t, 8, 64, true) })
}

// TestV5Concurrent_AppendersSoak runs the appender workload at 256 and 1024
// goroutines (soak layer).
func TestV5Concurrent_AppendersSoak(t *testing.T) {
	testlayers.RequireSoak(t)
	for _, g := range []int{256, 1024} {
		t.Run(fmt.Sprintf("G%d", g), func(t *testing.T) { v5RunAppenders(t, g, 16, false) })
	}
}

func v5RunAppenders(t *testing.T, goroutines, perG int, reclaim bool) {
	p := v5Path(t)
	w := v5Open(t, p, Options{SegmentSize: MinSegmentSize, SyncLatency: v5Latency()})
	var (
		wg, ckptWG sync.WaitGroup
		stop       atomic.Bool
		ckpts      atomic.Int64
		reclaimed  atomic.Int64
		failure    atomic.Pointer[error]
	)
	fail := func(err error) { failure.CompareAndSwap(nil, &err) }
	ckptWG.Go(func() { // checkpointer: horizon advances race every append
		for !stop.Load() {
			p0, err := w.BeginCheckpoint()
			if err != nil {
				fail(err)
				return
			}
			if p0 > w.InsertPos() || w.FPIHorizon() < p0 {
				fail(fmt.Errorf("BeginCheckpoint %d: insert %d horizon %d", p0, w.InsertPos(), w.FPIHorizon()))
				return
			}
			if err := w.SyncGroup(p0); err != nil && p0 > 0 {
				fail(err)
				return
			}
			if reclaim {
				if err := w.MarkCheckpoint(p0, p0); err != nil {
					fail(err)
					return
				}
				n, err := w.ReclaimSegments()
				if err != nil {
					fail(err)
					return
				}
				reclaimed.Add(n)
			}
			ckpts.Add(1)
			runtime.Gosched()
		}
	})
	for gi := range goroutines {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(gi), 3479)) //nolint:gosec // deterministic workload, not a secret
			var c Credits
			for seq := 0; seq < perG; seq++ {
				id := uint64(gi)<<32 | uint64(seq)
				pad := rng.IntN(8 << 10)
				if goroutines <= 8 && seq == perG/2 {
					pad = int(MinBufferBytes/2) + rng.IntN(1024) // bypasses the buffer
				}
				rec := v5SysRecord(t, id, pad)
				var (
					lsn int64
					err error
				)
				shape := rng.IntN(3)
				if shape == 2 && seq+1 == perG {
					shape = 0 // a run needs two sequence numbers
				}
				switch shape {
				case 0:
					lsn, err = w.AppendRecord(rec)
				case 1:
					// Credits for part of the frame: the rest comes from the pool.
					if err = w.AcquireCredits(context.Background(), &c, int64(rng.IntN(PagedHeaderSize+len(rec))+1)); err == nil {
						lsn, err = w.AppendRecordFPIWith(&c, func(int64) ([]byte, error) { return rec, nil })
						w.ReleaseCredits(&c)
					}
				default: // a run of two records
					seq++
					rec2 := v5SysRecord(t, uint64(gi)<<32|uint64(seq), 8)
					lsn, err = w.AppendRecordRun(func(emit func([]byte) (int64, error)) error {
						if _, err := emit(rec); err != nil {
							return err
						}
						_, err := emit(rec2)
						return err
					})
				}
				if err != nil {
					fail(fmt.Errorf("goroutine %d seq %d: %w", gi, seq, err))
					return
				}
				switch rng.IntN(8) {
				case 0:
					if err := w.SyncGroup(lsn); err != nil || w.DurablePos() < lsn {
						fail(fmt.Errorf("SyncGroup(%d): %w, durable %d", lsn, err, w.DurablePos()))
						return
					}
				case 1: // the write-back gate of a page whose LSN is lsn
					if err := w.EnsureDurable(uint64(lsn)); err != nil || w.DurablePos() < lsn {
						fail(fmt.Errorf("EnsureDurable(%d): %w, durable %d", lsn, err, w.DurablePos()))
						return
					}
				}
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		stop.Store(true)
		ckptWG.Wait()
		close(done)
	}()
	v5Watchdog(t, 2*time.Minute, done)
	if e := failure.Load(); e != nil {
		t.Fatal(*e)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	frames := v5CleanFrames(t, p)
	if !reclaim && len(frames) != goroutines*perG {
		t.Fatalf("read %d frames, want %d", len(frames), goroutines*perG)
	}
	next := make([]int, goroutines)
	for i := range next {
		next[i] = -1
	}
	for _, f := range frames {
		id := v5SysID(t, f.Payload)
		gi, seq := int(id>>32), int(uint32(id))
		if gi >= goroutines || (next[gi] >= 0 || !reclaim) && seq != max(next[gi], 0) {
			t.Fatalf("goroutine %d record %d out of order, duplicated or after a gap (want %d)", gi, seq, next[gi])
		}
		next[gi] = seq + 1
	}
	for gi, n := range next {
		if n >= 0 && n != perG {
			t.Fatalf("goroutine %d: log ends at record %d of %d", gi, n, perG)
		}
	}
	if ckpts.Load() == 0 || (reclaim && reclaimed.Load() == 0) {
		t.Fatalf("checkpoints %d, reclaimed %d bytes: the checkpointer did not race the appenders", ckpts.Load(), reclaimed.Load())
	}
	if segs := len(segmentPaths(t, p)); !reclaim && segs < 2 {
		t.Fatalf("%d segment(s): the workload never rolled over", segs)
	}
}

// v5PageChange is one page change as the FPI invariant checker sees it.
type v5PageChange struct {
	start    int64
	image    bool
	willInit bool
}

// v5CheckFPIInvariant checks the FPI rule over a paged log: for every redo
// point P0 a checkpoint began at, the first change logged at or after P0 to
// each page carries a full-page image (or is WILL_INIT). A page last changed
// before P0 has a page LSN ≤ P0, because frames reserved before
// BeginCheckpoint all end at or before it.
func v5CheckFPIInvariant(t *testing.T, frames []Frame, p0s []int64) error {
	t.Helper()
	pages := map[[2]uint64][]v5PageChange{}
	for _, f := range frames {
		v, err := DecodeRecord(f.Payload)
		if err != nil {
			return err
		}
		c := v.Blocks()
		for {
			b, ok := c.Next()
			if !ok {
				break
			}
			k := [2]uint64{uint64(b.FileKind), b.PageNo}
			pages[k] = append(pages[k], v5PageChange{start: int64(f.Pos), image: b.Flags&BlockImage != 0, willInit: b.Flags&BlockWillInit != 0})
		}
	}
	for k, changes := range pages {
		for _, p0 := range p0s {
			i := sort.Search(len(changes), func(i int) bool { return changes[i].start >= p0 })
			if i < len(changes) && !changes[i].image && !changes[i].willInit {
				return fmt.Errorf("page %v: first change after redo point %d (at %d) carries no full-page image", k, p0, changes[i].start)
			}
		}
	}
	return nil
}

// v5PageRecord encodes a WRITE record changing page pageNo: a full-page image
// (header-only, the rest elided as its hole) or a PUT op.
func v5PageRecord(pageNo uint64, image bool) ([]byte, error) {
	blk := Block{FileKind: 1, PageNo: pageNo}
	if image {
		blk.Image, blk.HoleOffset, blk.HoleBytes = v5Image(byte(pageNo), 64, PageSize-64), 64, PageSize-64
	} else {
		var o OpBuffer
		o.Put(64, []byte{byte(pageNo)})
		blk.Ops, _ = o.Bytes()
	}
	return EncodeRecord(nil, &Record{Type: RecWrite, TxID: 1, Blocks: []Block{blk}, Main: AppendWriteMain(nil, WriteMain{})})
}

// TestV5FPIInvariantChecker_DetectsStaleDecision is the negative control of
// the FPI race test: a change decided before a checkpoint began and appended
// after it without the re-check is reported by the checker.
func TestV5FPIInvariantChecker_DetectsStaleDecision(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{})
	rec, _ := v5PageRecord(1, true)
	pageLSN, err := w.AppendRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	stale := NeedsImage(uint64(pageLSN), w.FPIHorizon()) // false: page changed after the horizon
	p0, err := w.BeginCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	rec, _ = v5PageRecord(1, stale)
	if _, err := w.AppendRecord(rec); err != nil { // no re-check: the hazard
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := v5CheckFPIInvariant(t, v5CleanFrames(t, p), []int64{p0}); err == nil {
		t.Fatal("the checker accepted a post-checkpoint change without an image")
	}
}

// TestV5Concurrent_FPIInvariantUnderRedoPointAdvance races ≥ 1000 redo-point
// advances (BeginCheckpoint) against page changes logged with
// AppendRecordFPI[With] under per-page exclusive locks, and asserts no change
// after any redo point lacks a preceding image of its page logged after it.
func TestV5Concurrent_FPIInvariantUnderRedoPointAdvance(t *testing.T) {
	const (
		pages       = 16
		writers     = 8
		advances    = 1000
		minPerWrite = 100
		// maxPerAdvance bounds the changes between two redo points, and so the log: with
		// one processor the writers ran on for gigabytes while the redo points waited for
		// a turn (rmp #4039).
		maxPerAdvance = 64
	)
	p := v5Path(t)
	w := v5Open(t, p, Options{SyncLatency: v5Latency()})
	type page struct {
		mu  sync.Mutex // the page's exclusive latch
		lsn uint64
	}
	var pg [pages]page
	var (
		p0s      []int64
		ckptDone atomic.Bool
		failure  atomic.Pointer[error]
		wg       sync.WaitGroup
	)
	fail := func(err error) { failure.CompareAndSwap(nil, &err) }
	var changes, atAdvance atomic.Int64 // atAdvance: changes at the last redo point
	wg.Go(func() {
		defer ckptDone.Store(true)
		for range advances {
			// Each advance waits for a change since the previous one, so
			// every redo point lands among in-flight first modifications.
			for changes.Load() == atAdvance.Load() && failure.Load() == nil {
				runtime.Gosched()
			}
			p0, err := w.BeginCheckpoint()
			if err != nil {
				fail(err)
				return
			}
			p0s = append(p0s, p0)
			atAdvance.Store(changes.Load())
			runtime.Gosched()
		}
	})
	for wi := range writers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(wi), 77)) //nolint:gosec // deterministic workload, not a secret
			var c Credits
			for n := 0; n < minPerWrite || !ckptDone.Load(); n++ {
				for changes.Load() >= atAdvance.Load()+maxPerAdvance && !ckptDone.Load() && failure.Load() == nil {
					runtime.Gosched()
				}
				if failure.Load() != nil {
					return
				}
				credited := rng.IntN(2) == 0
				if credited {
					if err := w.AcquireCredits(context.Background(), &c, MaxWriteRecordBytes+PagedHeaderSize); err != nil {
						fail(err)
						return
					}
				}
				i := rng.IntN(pages)
				pg[i].mu.Lock()
				build := func(h int64) ([]byte, error) { return v5PageRecord(uint64(i)+1, NeedsImage(pg[i].lsn, h)) }
				var (
					lsn int64
					err error
				)
				if credited {
					lsn, err = w.AppendRecordFPIWith(&c, build)
				} else {
					lsn, err = w.AppendRecordFPI(build)
				}
				if err == nil {
					pg[i].lsn = uint64(lsn)
				}
				pg[i].mu.Unlock()
				w.ReleaseCredits(&c)
				if err != nil {
					fail(err)
					return
				}
				changes.Add(1)
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	v5Watchdog(t, 2*time.Minute, done)
	if e := failure.Load(); e != nil {
		t.Fatal(*e)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	frames := v5CleanFrames(t, p)
	if int64(len(frames)) != changes.Load() || len(p0s) != advances {
		t.Fatalf("%d frames for %d changes, %d redo points", len(frames), changes.Load(), len(p0s))
	}
	if err := v5CheckFPIInvariant(t, frames, p0s); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d changes against %d redo-point advances", changes.Load(), advances)
}

// TestV5Concurrent_CreditsUnderLatchesNoDeadlock: goroutines take credits
// holding no latch, then append under a contended page lock with them, at 1,
// 8 and 64 goroutines; with more holders than the credit cap admits at once,
// every goroutine must still finish (3390 C8).
func TestV5Concurrent_CreditsUnderLatchesNoDeadlock(t *testing.T) {
	for _, g := range v5Levels {
		t.Run(fmt.Sprintf("G%d", g), func(t *testing.T) {
			p := v5Path(t)
			w := v5Open(t, p, Options{SegmentSize: MinSegmentSize, SyncLatency: v5Latency()})
			var latches [4]sync.Mutex
			const iters = 12
			var wg sync.WaitGroup
			var failure atomic.Pointer[error]
			for gi := range g {
				wg.Go(func() {
					var c Credits
					for it := range iters {
						if err := w.AcquireCredits(context.Background(), &c, MaxWriteRecordBytes+PagedHeaderSize); err != nil {
							failure.CompareAndSwap(nil, &err)
							return
						}
						l := &latches[(gi+it)%len(latches)]
						l.Lock()
						rec := v5SysRecord(t, uint64(gi)<<32|uint64(it), 16<<10)
						lsn, err := w.AppendRecordFPIWith(&c, func(int64) ([]byte, error) { return rec, nil })
						l.Unlock()
						w.ReleaseCredits(&c)
						if err == nil && it%4 == 3 {
							err = w.SyncGroup(lsn)
						}
						if err != nil {
							failure.CompareAndSwap(nil, &err)
							return
						}
					}
				})
			}
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			v5Watchdog(t, 2*time.Minute, done)
			if e := failure.Load(); e != nil {
				t.Fatal(*e)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if n := len(v5CleanFrames(t, p)); n != g*iters {
				t.Fatalf("read %d frames, want %d", n, g*iters)
			}
		})
	}
}

// TestV5Concurrent_CloseDrainsInFlightAppends: Close races 8 appenders. Every
// append that returned success is in the log after Close, and nothing else is.
func TestV5Concurrent_CloseDrainsInFlightAppends(t *testing.T) {
	p := v5Path(t)
	w := v5Open(t, p, Options{SyncLatency: v5Latency()})
	const g = 8
	var (
		mu    sync.Mutex
		acked = map[uint64]bool{}
		wg    sync.WaitGroup
		bad   atomic.Pointer[error]
	)
	for gi := range g {
		wg.Go(func() {
			for seq := uint64(0); ; seq++ {
				id := uint64(gi)<<32 | seq
				_, err := w.AppendRecord(v5SysRecord(t, id, 256))
				if errors.Is(err, ErrWriterClosed) {
					return
				}
				if err != nil {
					bad.CompareAndSwap(nil, &err)
					return
				}
				mu.Lock()
				acked[id] = true
				mu.Unlock()
			}
		})
	}
	for w.Stats().Frames < 2000 {
		runtime.Gosched()
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	v5Watchdog(t, time.Minute, done)
	if e := bad.Load(); e != nil {
		t.Fatal(*e)
	}
	frames := v5CleanFrames(t, p)
	got := make(map[uint64]bool, len(frames))
	for _, f := range frames {
		got[v5SysID(t, f.Payload)] = true
	}
	if len(got) != len(frames) || len(got) != len(acked) {
		t.Fatalf("log holds %d frames (%d distinct), %d appends acknowledged", len(frames), len(got), len(acked))
	}
	for id := range acked {
		if !got[id] {
			t.Fatalf("acknowledged append %#x lost by Close", id)
		}
	}
}

// TestV5Concurrent_PoisonReleasesEveryone: a segment write fails while 8
// goroutines append and sync. Every goroutine terminates (none waits forever
// for credits or a sync), each sync that returned nil is in the log, and the
// log reads clean.
func TestV5Concurrent_PoisonReleasesEveryone(t *testing.T) {
	p := v5Path(t)
	fsys := testfs.NewFS(testfs.FSOptions{})
	t.Cleanup(func() { _ = fsys.Close() })
	w, err := OpenFSWithOptions(errorWALFS{fsys}, p, Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes, SyncLatency: v5Latency()})
	if err != nil {
		t.Fatal(err)
	}
	fsys.Arm(testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: testfs.PathBase("*.wal"), Err: testfs.ErrInjected, Skip: 20}) // all from then on: one alone can hit zeros that the writer can do without
	const g = 8
	var (
		mu      sync.Mutex
		durable []uint64
		wg      sync.WaitGroup
	)
	for gi := range g {
		wg.Go(func() {
			var c Credits
			for seq := uint64(0); seq < 1<<20; seq++ {
				id := uint64(gi)<<32 | seq
				rec := v5SysRecord(t, id, 4<<10)
				if err := w.AcquireCredits(context.Background(), &c, int64(PagedHeaderSize+len(rec))); err != nil {
					return
				}
				lsn, err := w.AppendRecordFPIWith(&c, func(int64) ([]byte, error) { return rec, nil })
				w.ReleaseCredits(&c)
				if err != nil {
					return
				}
				if err := w.SyncGroup(lsn); err != nil {
					return
				}
				mu.Lock()
				durable = append(durable, id)
				mu.Unlock()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	v5Watchdog(t, time.Minute, done)
	if !errors.Is(w.Poisoned(), ErrDurabilityFailed) {
		t.Fatalf("writer not poisoned: %v", w.Poisoned())
	}
	_ = w.Close() // returns the sticky error
	frames := v5CleanFrames(t, p)
	got := map[uint64]bool{}
	for _, f := range frames {
		got[v5SysID(t, f.Payload)] = true
	}
	for _, id := range durable {
		if !got[id] {
			t.Fatalf("acknowledged durable record %#x missing after poison", id)
		}
	}
	t.Logf("%d durable acknowledgements before the fault, %d frames kept", len(durable), len(frames))
}
