package wal

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Tests of the targeted wake of the paged writer's group commit (sprint 382
// task 3521): a committer whose position a finished fsync covered returns
// without waiting for a later round; a failed fsync, or Close, releases every
// parked committer; under concurrent commits with injected fsync failures no
// wake-up is lost and no commit is acknowledged before the bytes holding it
// were fsynced.

// syncSeamFS wraps the os backend: every segment file it opens runs the hook,
// when one is installed, at the start of Sync, and counts the bytes written to
// it and those an fsync that returned nil covered.
type syncSeamFS struct {
	walFS
	hook atomic.Pointer[func() error]

	// written and synced count segment bytes since the last reset; synced is
	// frozen once failed is set, because the poison's own truncating Sync
	// covers no discarded byte.
	written atomic.Int64
	synced  atomic.Int64
	failed  atomic.Bool
}

func newSyncSeamFS() *syncSeamFS { return &syncSeamFS{walFS: osWALFS{}} }

// setHook installs fn as the Sync hook; nil removes it.
func (s *syncSeamFS) setHook(fn func() error) {
	if fn == nil {
		s.hook.Store(nil)
		return
	}
	s.hook.Store(&fn)
}

// reset zeroes the byte counters; call it when no write is in flight.
func (s *syncSeamFS) reset() {
	s.written.Store(0)
	s.synced.Store(0)
	s.failed.Store(false)
}

func (s *syncSeamFS) OpenFile(path string, flag int) (WALFile, error) {
	f, err := s.walFS.OpenFile(path, flag)
	if err != nil || !strings.HasSuffix(path, ".wal") {
		return f, err
	}
	return &syncSeamFile{WALFile: f, fs: s}, nil
}

type syncSeamFile struct {
	WALFile
	fs *syncSeamFS
}

func (f *syncSeamFile) Write(b []byte) (int, error) {
	n, err := f.WALFile.Write(b)
	f.fs.written.Add(int64(n))
	return n, err
}

func (f *syncSeamFile) Sync() error {
	// The writer holds its write lock across every Sync, so no Write runs
	// between this load and the fsync.
	upto := f.fs.written.Load()
	if h := f.fs.hook.Load(); h != nil {
		if err := (*h)(); err != nil {
			f.fs.failed.Store(true)
			return err
		}
	}
	if err := f.WALFile.Sync(); err != nil {
		f.fs.failed.Store(true)
		return err
	}
	if !f.fs.failed.Load() {
		f.fs.synced.Store(upto)
	}
	return nil
}

// openSeamWriter opens a paged writer at walPath through fsys and closes it at
// cleanup.
func openSeamWriter(t *testing.T, fsys *syncSeamFS, walPath string) *Writer {
	t.Helper()
	w, err := OpenFSWithOptions(fsys, walPath, Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes})
	if err != nil {
		t.Fatalf("open paged writer: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// appendSys appends a SYS record carrying id and returns its LSN.
func appendSys(t *testing.T, w *Writer, id uint64) int64 {
	t.Helper()
	lsn, err := w.AppendRecord(v5SysRecord(t, id, 64))
	if err != nil {
		t.Fatalf("AppendRecord(%d): %v", id, err)
	}
	return lsn
}

// syncAsync runs w.SyncGroup(lsn) on a new goroutine and returns its result
// channel.
func syncAsync(w *Writer, lsn int64) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- w.SyncGroup(lsn) }()
	return ch
}

// waitParked waits until n goroutines are blocked inside w's group-commit
// wait, excluding a leader blocked in the Sync hook. It reads every
// goroutine's stack: the blocked state is the scheduler's, so the test needs no
// hook in the code under test and runs unchanged against any implementation.
func waitParked(t *testing.T, w *Writer, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, stacks := parkedNow(w)
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d committers parked after 10s:\n%s", got, n, stacks)
		}
		time.Sleep(time.Millisecond)
	}
}

// parkedNow returns the number of goroutines that are blocked inside w's group-commit wait, and the
// stacks of all.
func parkedNow(w *Writer) (n int, stacks []byte) {
	frame := fmt.Sprintf("(*pagedLog).syncTo(%p", w.pl)
	buf := make([]byte, 1<<20)
	m := runtime.Stack(buf, true)
	for _, g := range strings.Split(string(buf[:m]), "\n\n") {
		head, _, _ := strings.Cut(g, "\n")
		if strings.Contains(g, frame) && !strings.Contains(g, "(*syncSeamFile).Sync") && !strings.Contains(g, ").PublishGroup(") &&
			!strings.Contains(head, "[running]") && !strings.Contains(head, "[runnable]") {
			n++
		}
	}
	return n, buf[:m]
}

// syncGate holds a Sync hook call until it is opened; opening is idempotent.
type syncGate struct {
	ch   chan struct{}
	once sync.Once
}

func newSyncGate() *syncGate { return &syncGate{ch: make(chan struct{})} }

func (g *syncGate) open() { g.once.Do(func() { close(g.ch) }) }

// gatedHook returns a Sync hook that reports the 1-based number of each call on
// entered and holds call i until gates[i-1] is opened, then returns errs[i-1];
// calls past len(gates) pass straight through. Every gate is opened at cleanup,
// so a failed test never leaves a committer blocked in the hook.
func gatedHook(t *testing.T, entered chan<- int, gates []*syncGate, errs []error) func() error {
	t.Cleanup(func() {
		for _, g := range gates {
			g.open()
		}
	})
	var calls atomic.Int32
	return func() error {
		i := int(calls.Add(1))
		if i > len(gates) {
			return nil
		}
		entered <- i
		<-gates[i-1].ch
		return errs[i-1]
	}
}

// awaitEntered waits for the Sync hook to report call want.
func awaitEntered(t *testing.T, entered <-chan int, want int) {
	t.Helper()
	select {
	case got := <-entered:
		if got != want {
			t.Fatalf("fsync %d entered, want %d", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("fsync %d not entered after 10s", want)
	}
}

// TestPagedGroupCommit_DurableFollowerSkipsLaterRound is the regression test of
// task 3521. A leads round 1 and blocks in its fsync; B's record was reserved
// before A drained, so round 1 covers it; C's record was reserved after, so it
// needs round 2. C parks first, then B. When round 1 completes, C leads round 2
// and blocks in its fsync. B must return as soon as round 1 completes, while
// round 2's fsync is still held. Before the fix a committer learnt durability
// only by taking the write lock, which C took first and held across round 2's
// fsync: B waited for a round that did not concern it.
func TestPagedGroupCommit_DurableFollowerSkipsLaterRound(t *testing.T) {
	fsys := newSyncSeamFS()
	w := openSeamWriter(t, fsys, v5Path(t))
	lsnA := appendSys(t, w, 1)
	lsnB := appendSys(t, w, 2)

	entered := make(chan int, 4)
	gate1, gate2 := newSyncGate(), newSyncGate()
	fsys.setHook(gatedHook(t, entered, []*syncGate{gate1, gate2}, []error{nil, nil}))

	doneA := syncAsync(w, lsnA)
	awaitEntered(t, entered, 1) // A holds the write lock in round 1's fsync
	lsnC := appendSys(t, w, 3)
	doneC := syncAsync(w, lsnC)
	waitParked(t, w, 1)
	doneB := syncAsync(w, lsnB)
	waitParked(t, w, 2)

	gate1.open()
	if err := <-doneA; err != nil {
		t.Fatalf("leader A: %v", err)
	}
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("follower B: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follower B, durable since round 1, still waits while round 2's fsync is held")
	}
	if d := w.DurablePos(); d < lsnB {
		t.Fatalf("B acknowledged with the durable position %d below its LSN %d", d, lsnB)
	}
	awaitEntered(t, entered, 2) // C leads round 2
	gate2.open()
	if err := <-doneC; err != nil {
		t.Fatalf("committer C: %v", err)
	}
	if d := w.DurablePos(); d < lsnC {
		t.Fatalf("durable position %d below C's LSN %d", d, lsnC)
	}
}

// TestPagedGroupCommit_ReleaseAllParked: a leader's fsync ends while seven
// committers are parked behind it. A failed fsync wakes all of them with the
// sticky error; a Close racing the round wakes all of them with nil (their
// records were written and fsynced) or ErrWriterClosed. None hangs, and every
// nil is backed by a record in the log.
func TestPagedGroupCommit_ReleaseAllParked(t *testing.T) {
	const parked = 7
	injected := errors.New("injected fsync failure")
	tests := []struct {
		name     string
		syncErr  error
		closeRun bool
	}{
		{name: "fsync failure", syncErr: injected},
		{name: "close", closeRun: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := newSyncSeamFS()
			walPath := v5Path(t)
			w := openSeamWriter(t, fsys, walPath)
			lsnA := appendSys(t, w, 100)

			entered := make(chan int, 1)
			gate := newSyncGate()
			fsys.setHook(gatedHook(t, entered, []*syncGate{gate}, []error{tc.syncErr}))

			doneA := syncAsync(w, lsnA)
			awaitEntered(t, entered, 1)
			dones := make([]<-chan error, parked)
			for i := range parked {
				dones[i] = syncAsync(w, appendSys(t, w, uint64(i)))
			}
			waitParked(t, w, parked)

			var closeErr chan error
			if tc.closeRun {
				closeErr = make(chan error, 1)
				go func() { closeErr <- w.Close() }()
				for !w.closed.Load() {
					runtime.Gosched()
				}
			}
			gate.open()

			errA := <-doneA
			acked := map[uint64]bool{}
			for i, d := range dones {
				var err error
				select {
				case err = <-d:
				case <-time.After(10 * time.Second):
					t.Fatalf("parked committer %d not released after 10s", i)
				}
				switch {
				case tc.syncErr != nil:
					if !errors.Is(err, ErrDurabilityFailed) || !errors.Is(err, injected) {
						t.Fatalf("committer %d: %v, want the sticky fsync error", i, err)
					}
				case err == nil:
					acked[uint64(i)] = true
				case !errors.Is(err, ErrWriterClosed):
					t.Fatalf("committer %d: %v, want nil or ErrWriterClosed", i, err)
				}
			}
			if tc.syncErr != nil {
				if !errors.Is(errA, injected) {
					t.Fatalf("leader: %v, want the injected error", errA)
				}
				return
			}
			if errA != nil {
				t.Fatalf("leader: %v", errA)
			}
			if err := <-closeErr; err != nil {
				t.Fatalf("Close: %v", err)
			}
			got := map[uint64]bool{}
			for _, f := range v5CleanFrames(t, walPath) {
				got[v5SysID(t, f.Payload)] = true
			}
			for id := range acked {
				if !got[id] {
					t.Fatalf("acknowledged record %d missing from the log", id)
				}
			}
		})
	}
}

// TestPagedGroupCommit_StressFsyncFailure: G goroutines (8 and 64) commit
// records concurrently while one fsync, at a seeded random call, fails. Every
// goroutine terminates (no lost wake-up: a watchdog fails a hang with every
// stack); every acknowledged LSN lies within the bytes a successful fsync
// covered when SyncGroup returned; every failure is the sticky error; every
// acknowledged record is in the log. The no-failure rounds check the same
// properties with every commit acknowledged.
func TestPagedGroupCommit_StressFsyncFailure(t *testing.T) {
	const perG = 24
	injected := errors.New("injected fsync failure")
	for _, g := range []int{8, 64} {
		for seed := uint64(1); seed <= 4; seed++ {
			t.Run(fmt.Sprintf("G=%d/seed=%d", g, seed), func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, uint64(g))) //nolint:gosec // G404: a seeded test schedule, not a secret
				failAt := int32(0)                            // seed 1: no failure
				if seed > 1 {
					failAt = 1 + rng.Int32N(int32(g*perG/4))
				}
				fsys := newSyncSeamFS()
				walPath := v5Path(t)
				w := openSeamWriter(t, fsys, walPath)
				base := w.insertPos.Load()
				fsys.reset()
				var calls atomic.Int32
				fsys.setHook(func() error {
					n := calls.Add(1)
					// A short, varied fsync keeps rounds overlapping on a RAM drive.
					time.Sleep(time.Duration(n%4) * 20 * time.Microsecond)
					if n == failAt {
						return injected
					}
					return nil
				})

				var (
					mu    sync.Mutex
					acked []uint64
					wg    sync.WaitGroup
					bad   atomic.Value
				)
				for gi := range g {
					wg.Go(func() {
						for i := range perG {
							id := uint64(gi)<<32 | uint64(i)
							lsn, err := w.AppendRecord(v5SysRecord(t, id, 32))
							if err == nil {
								err = w.SyncGroup(lsn)
							}
							if err != nil {
								if !errors.Is(err, ErrDurabilityFailed) {
									bad.CompareAndSwap(nil, fmt.Sprintf("commit %#x: %v", id, err))
								}
								return
							}
							if s := fsys.synced.Load(); lsn-base > s {
								bad.CompareAndSwap(nil, fmt.Sprintf("commit %#x acknowledged at LSN %d beyond the fsynced %d bytes", id, lsn-base, s))
							}
							mu.Lock()
							acked = append(acked, id)
							mu.Unlock()
						}
					})
				}
				done := make(chan struct{})
				go func() { wg.Wait(); close(done) }()
				v5Watchdog(t, time.Minute, done)
				if v := bad.Load(); v != nil {
					t.Fatal(v)
				}
				poisoned := w.Poisoned()
				if failAt > 0 && calls.Load() >= failAt && !errors.Is(poisoned, injected) {
					t.Fatalf("fsync %d failed but the writer is not poisoned: %v", failAt, poisoned)
				}
				if poisoned == nil && len(acked) != g*perG {
					t.Fatalf("%d of %d commits acknowledged on a healthy writer", len(acked), g*perG)
				}
				fsys.setHook(nil)
				_ = w.Close() // returns the sticky error of a poisoned writer
				got := map[uint64]bool{}
				for _, f := range v5CleanFrames(t, walPath) {
					got[v5SysID(t, f.Payload)] = true
				}
				for _, id := range acked {
					if !got[id] {
						t.Fatalf("acknowledged record %#x missing from the log", id)
					}
				}
				t.Logf("fail at fsync %d of %d; %d of %d commits acknowledged", failAt, calls.Load(), len(acked), g*perG)
			})
		}
	}
}
