package pagecache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	bA = MakeBinding(1, 10)
	bB = MakeBinding(1, 11)
)

func TestStateWordLayout(t *testing.T) {
	_, ft := smallTable(t, 1)
	st := ft.State(0)
	if st.FrameState() != FrameFree || st.Exclusive() || st.Shared() != 0 || st.Dirty() || st.Pins() != 0 || st.Usage() != 0 {
		t.Fatalf("new frame state %#x", uint64(st))
	}
	if ft.Binding(0) != Unbound {
		t.Fatal("new frame bound")
	}
	if MakeBinding(3, MaxPageNo+1) != Unbound {
		t.Fatal("out-of-range page did not yield Unbound")
	}
	b := MakeBinding(255, MaxPageNo)
	if b.File() != 255 || b.Page() != MaxPageNo {
		t.Fatalf("binding round trip: file %d page %d", b.File(), b.Page())
	}
	for range MaxPins {
		if !ft.Pin(0) {
			t.Fatal("pin refused below MaxPins")
		}
	}
	if ft.Pin(0) {
		t.Fatal("pin accepted above MaxPins")
	}
	if ft.State(0).Pins() != MaxPins {
		t.Fatalf("pins = %d", ft.State(0).Pins())
	}
	for range MaxPins + 1 { // one extra Unpin must leave the count at zero
		ft.Unpin(0)
	}
	if ft.State(0).Pins() != 0 {
		t.Fatalf("pins = %d after unpinning", ft.State(0).Pins())
	}
	for range UsageMax + 2 {
		ft.Touch(0)
	}
	if ft.State(0).Usage() != UsageMax {
		t.Fatalf("usage = %d, want saturation at %d", ft.State(0).Usage(), UsageMax)
	}
	if _, err := NewFrameTable(0, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewFrameTable(0) = %v", err)
	}
}

// TestOptimisticValidation covers the optimistic read rule (§1.3): metadata
// writes (shared count, pins, usage, dirty) never invalidate a section; an
// exclusive acquisition or release does; a frame that is latched, not BOUND,
// or bound to another page refuses to begin.
func TestOptimisticValidation(t *testing.T) {
	_, ft := smallTable(t, 2)
	if _, ok := ft.OptimisticBegin(0, bA); ok {
		t.Fatal("began on a FREE frame")
	}
	bindFrame(t, ft, 0, bA)
	if _, ok := ft.OptimisticBegin(0, bB); ok {
		t.Fatal("began for a page the frame does not hold")
	}
	v, ok := ft.OptimisticBegin(0, bA)
	if !ok {
		t.Fatal("did not begin on a BOUND frame")
	}
	if !ft.SharedTryAcquire(0) {
		t.Fatal("shared")
	}
	ft.Pin(0)
	ft.Touch(0)
	ft.MarkDirty(0, 7)
	ft.Unpin(0)
	ft.SharedRelease(0)
	if !ft.Validate(0, v) {
		t.Fatal("metadata change invalidated the section")
	}
	if !ft.ExclusiveTryAcquire(0) {
		t.Fatal("exclusive")
	}
	if ft.Validate(0, v) {
		t.Fatal("section validated while X is held")
	}
	if _, ok := ft.OptimisticBegin(0, bA); ok {
		t.Fatal("began while X is held")
	}
	ft.ExclusiveRelease(0)
	if ft.Validate(0, v) {
		t.Fatal("section validated after an X release")
	}
	v2, ok := ft.OptimisticBegin(0, bA)
	if !ok || v2 == v {
		t.Fatalf("version not bumped: %d -> %d (%v)", v, v2, ok)
	}
	// A rebinding under X fails both the old section and a new begin for the
	// old page.
	ft.ExclusiveTryAcquire(0)
	ft.Bind(0, bB)
	ft.ExclusiveRelease(0)
	if ft.Validate(0, v2) {
		t.Fatal("section survived a rebinding")
	}
	if _, ok := ft.OptimisticBegin(0, bA); ok {
		t.Fatal("began for the page the frame no longer holds")
	}
	// The version wraps modulo 2^40 without touching X.
	ft.state[1].Store(versionMask | uint64(FrameBound)<<frameStateShift)
	ft.binding[1].Store(uint64(bA))
	ft.ExclusiveTryAcquire(1)
	ft.ExclusiveRelease(1)
	if s := ft.State(1); s.Version() != 0 || s.Exclusive() || s.FrameState() != FrameBound {
		t.Fatalf("version wrap: %#x", uint64(s))
	}
}

// TestFailedOptimisticValidationInterleaving forces the failed-validation
// path deterministically: a reader begins and copies, a writer changes the
// words under X and releases, and the reader's validation fails, so it never
// decodes the torn copy.
func TestFailedOptimisticValidationInterleaving(t *testing.T) {
	a, ft := smallTable(t, 1)
	bindFrame(t, ft, 0, bA)
	a.StoreWords(0, 0, []uint64{1, 1})
	v, ok := ft.OptimisticBegin(0, bA)
	if !ok {
		t.Fatal("begin")
	}
	var first [1]uint64
	a.CopyWords(0, 0, first[:]) // reader copies word 0 ...
	if err := ft.ExclusiveAcquire(ctxT(t), 0); err != nil {
		t.Fatal(err)
	}
	a.StoreWords(0, 0, []uint64{2, 2}) // ... a writer changes both words ...
	ft.ExclusiveRelease(0)
	var second [1]uint64
	a.CopyWords(0, 1, second[:]) // ... and the reader copies word 1: torn.
	if first[0] == second[0] {
		t.Fatal("interleaving did not tear the copy")
	}
	if ft.Validate(0, v) {
		t.Fatal("torn copy validated")
	}
	// The retry sees a consistent image.
	v, ok = ft.OptimisticBegin(0, bA)
	var w [2]uint64
	a.CopyWords(0, 0, w[:])
	if !ok || !ft.Validate(0, v) || w[0] != w[1] {
		t.Fatalf("retry: ok %v words %v", ok, w)
	}
}

// TestSharedExclusiveInterleaving forces the shared and exclusive paths: X
// excludes S and X; S excludes X but admits S; a blocked acquirer parks and is
// woken by the release.
func TestSharedExclusiveInterleaving(t *testing.T) {
	_, ft := smallTable(t, 1)
	ctx := ctxT(t)
	for range 2 {
		if !ft.SharedTryAcquire(0) {
			t.Fatal("two shared holders refused")
		}
	}
	if ft.ExclusiveTryAcquire(0) {
		t.Fatal("X granted while S held")
	}
	got := make(chan error, 1)
	go func() { got <- ft.ExclusiveAcquire(ctx, 0) }()
	waitFor(t, "writer to park", func() bool { return ft.State(0).Waiters() })
	ft.SharedRelease(0)
	select {
	case err := <-got:
		t.Fatalf("X granted with one S holder left: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	ft.SharedRelease(0)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if !ft.State(0).Exclusive() || ft.SharedTryAcquire(0) || ft.ExclusiveTryAcquire(0) {
		t.Fatal("X does not exclude")
	}
	sh := make(chan error, 1)
	go func() { sh <- ft.SharedAcquire(ctx, 0) }()
	waitFor(t, "reader to park", func() bool { return ft.State(0).Waiters() })
	ft.ExclusiveRelease(0)
	if err := <-sh; err != nil {
		t.Fatal(err)
	}
	if ft.State(0).Shared() != 1 {
		t.Fatalf("shared = %d", ft.State(0).Shared())
	}
	ft.SharedRelease(0)
	// An unheld release leaves the word untouched.
	before := ft.State(0)
	ft.SharedRelease(0)
	if ft.State(0) != before {
		t.Fatal("unheld SharedRelease changed the state word")
	}
}

// TestSharedSaturation: the 128th shared acquirer waits until a holder leaves.
func TestSharedSaturation(t *testing.T) {
	_, ft := smallTable(t, 1)
	for range MaxShared {
		if !ft.SharedTryAcquire(0) {
			t.Fatal("shared refused below MaxShared")
		}
	}
	if ft.SharedTryAcquire(0) {
		t.Fatal("shared granted above MaxShared")
	}
	got := make(chan error, 1)
	go func() { got <- ft.SharedAcquire(ctxT(t), 0) }()
	waitFor(t, "reader to park", func() bool { return ft.State(0).Waiters() })
	ft.SharedRelease(0)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if ft.State(0).Shared() != MaxShared {
		t.Fatalf("shared = %d", ft.State(0).Shared())
	}
	for range MaxShared {
		ft.SharedRelease(0)
	}
}

// TestWriterPrecedence: a parked writer sets X_PENDING, which makes new shared
// acquirers wait (and try-acquirers fail) until the writer has had the latch;
// optimistic readers are unaffected.
func TestWriterPrecedence(t *testing.T) {
	_, ft := smallTable(t, 1)
	bindFrame(t, ft, 0, bA)
	ctx := ctxT(t)
	if !ft.SharedTryAcquire(0) {
		t.Fatal("shared")
	}
	var order []string
	var mu sync.Mutex
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	wDone := make(chan struct{})
	go func() {
		defer close(wDone)
		if err := ft.ExclusiveAcquire(ctx, 0); err != nil {
			t.Error(err)
			return
		}
		note("writer")
		ft.ExclusiveRelease(0)
	}()
	waitFor(t, "X_PENDING", func() bool { return ft.State(0).ExclusivePending() })
	if ft.SharedTryAcquire(0) {
		t.Fatal("new shared acquirer passed a waiting writer")
	}
	if _, ok := ft.OptimisticBegin(0, bA); !ok {
		t.Fatal("X_PENDING blocked an optimistic reader")
	}
	rDone := make(chan struct{})
	go func() {
		defer close(rDone)
		if err := ft.SharedAcquire(ctx, 0); err != nil {
			t.Error(err)
			return
		}
		note("reader")
		ft.SharedRelease(0)
	}()
	time.Sleep(5 * time.Millisecond)
	mu.Lock()
	early := len(order)
	mu.Unlock()
	if early != 0 {
		t.Fatalf("acquired while the first reader holds S: %v", order)
	}
	ft.SharedRelease(0)
	<-wDone
	<-rDone
	if len(order) != 2 || order[0] != "writer" {
		t.Fatalf("order = %v, want writer first", order)
	}
}

// TestLatchCancellation: a parked acquirer returns ctx's error holding
// nothing, and a cancelled writer withdraws X_PENDING so that shared
// acquirers are not stranded behind it.
func TestLatchCancellation(t *testing.T) {
	t.Run("exclusive", func(t *testing.T) {
		_, ft := smallTable(t, 1)
		ft.SharedTryAcquire(0)
		ctx, cancel := context.WithCancel(context.Background())
		got := make(chan error, 1)
		go func() { got <- ft.ExclusiveAcquire(ctx, 0) }()
		waitFor(t, "X_PENDING", func() bool { return ft.State(0).ExclusivePending() })
		cancel()
		if err := <-got; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		s := ft.State(0)
		if s.Exclusive() || s.ExclusivePending() || s.Shared() != 1 {
			t.Fatalf("state after cancel: %#x", uint64(s))
		}
		if !ft.SharedTryAcquire(0) {
			t.Fatal("shared acquirer stranded behind a cancelled writer")
		}
	})
	t.Run("exclusive with a second writer", func(t *testing.T) {
		_, ft := smallTable(t, 1)
		ft.SharedTryAcquire(0)
		ctx, cancel := context.WithCancel(context.Background())
		got := make(chan error, 1)
		go func() { got <- ft.ExclusiveAcquire(ctx, 0) }()
		waitFor(t, "first writer parked", func() bool { return ft.State(0).ExclusivePending() })
		other := make(chan error, 1)
		go func() { other <- ft.ExclusiveAcquire(ctxT(t), 0) }()
		sh := &ft.waits.shards[0]
		waitFor(t, "second writer parked", func() bool {
			sh.mu.Lock()
			defer sh.mu.Unlock()
			n := 0
			for q := sh.head; q != nil; q = q.next {
				n++
			}
			return n == 2
		})
		cancel()
		if err := <-got; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if !ft.State(0).ExclusivePending() {
			t.Fatal("X_PENDING dropped while another writer still waits")
		}
		ft.SharedRelease(0)
		if err := <-other; err != nil {
			t.Fatal(err)
		}
		ft.ExclusiveRelease(0)
	})
	t.Run("shared", func(t *testing.T) {
		_, ft := smallTable(t, 1)
		ft.ExclusiveTryAcquire(0)
		ctx, cancel := context.WithCancel(context.Background())
		got := make(chan error, 1)
		go func() { got <- ft.SharedAcquire(ctx, 0) }()
		waitFor(t, "reader parked", func() bool { return ft.State(0).Waiters() })
		cancel()
		if err := <-got; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		ft.ExclusiveRelease(0)
		if s := ft.State(0); s.Shared() != 0 || s.Exclusive() {
			t.Fatalf("state after cancel: %#x", uint64(s))
		}
	})
	t.Run("wait unlocked", func(t *testing.T) {
		_, ft := smallTable(t, 1)
		ft.ExclusiveTryAcquire(0)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := ft.WaitUnlocked(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		ft.ExclusiveRelease(0)
		if err := ft.WaitUnlocked(ctxT(t), 0); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("already cancelled", func(t *testing.T) {
		_, ft := smallTable(t, 1)
		ft.ExclusiveTryAcquire(0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := ft.ExclusiveAcquire(ctx, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if ft.State(0).ExclusivePending() {
			t.Fatal("cancelled writer left X_PENDING")
		}
	})
}

// TestBindingCheckedWaitersGiveUpOnRebind is the unit-level regression of
// sprint 382 task 3436 fix 3 (FINDING 4651, NOTE 4695): a goroutine parked on
// frame f for page b gives up (false, holding nothing) when f is rebound to
// another page while a third goroutine still holds X; a waiter arriving after
// the detach never parks.
func TestBindingCheckedWaitersGiveUpOnRebind(t *testing.T) {
	type acquire func(ctx context.Context, ft *FrameTable, f uint32, b Binding) (bool, error)
	modes := []struct {
		name string
		fn   acquire
	}{
		{"exclusive", func(ctx context.Context, ft *FrameTable, f uint32, b Binding) (bool, error) {
			return ft.ExclusiveAcquireBound(ctx, f, b)
		}},
		{"shared", func(ctx context.Context, ft *FrameTable, f uint32, b Binding) (bool, error) {
			return ft.SharedAcquireBound(ctx, f, b)
		}},
		{"wait unlocked", func(ctx context.Context, ft *FrameTable, f uint32, b Binding) (bool, error) {
			return ft.waitUnlocked(ctx, f, b)
		}},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			_, ft := smallTable(t, 1)
			bindFrame(t, ft, 0, bA)
			if !ft.ExclusiveTryAcquire(0) { // the third goroutine's latch
				t.Fatal("X")
			}
			type res struct {
				ok  bool
				err error
			}
			got := make(chan res, 1)
			go func() {
				ok, err := m.fn(ctxT(t), ft, 0, bA)
				got <- res{ok, err}
			}()
			waitFor(t, "waiter parked", func() bool { return ft.State(0).Waiters() })
			ft.Bind(0, bB) // eviction hands the frame to another page, X still held
			r := <-got
			if r.ok || r.err != nil {
				t.Fatalf("waiter returned (%v, %v), want (false, nil)", r.ok, r.err)
			}
			if s := ft.State(0); s.Shared() != 0 || s.ExclusivePending() {
				t.Fatalf("waiter left state %#x", uint64(s))
			}
			// After the detach: a new waiter for bA returns at once.
			ft.Bind(0, Unbound)
			ft.SetFrameState(0, FrameFree)
			within(t, "late waiter", func() {
				ok, err := m.fn(ctxT(t), ft, 0, bA)
				if ok || err != nil {
					t.Errorf("late waiter returned (%v, %v)", ok, err)
				}
			})
			ft.ExclusiveRelease(0)
			// The frame's next page must not strand shared acquirers behind
			// the withdrawn waiter.
			if !ft.SharedTryAcquire(0) {
				t.Fatalf("shared acquisition refused after the holder released: %#x", uint64(ft.State(0)))
			}
			ft.SharedRelease(0)
		})
	}
	t.Run("granted then rebound", func(t *testing.T) {
		// The latch is free but the frame holds another page: the bound
		// acquisition releases it and reports false.
		_, ft := smallTable(t, 1)
		bindFrame(t, ft, 0, bB)
		if ok, err := ft.ExclusiveAcquireBound(ctxT(t), 0, bA); ok || err != nil {
			t.Fatalf("(%v, %v)", ok, err)
		}
		if ok, err := ft.SharedAcquireBound(ctxT(t), 0, bA); ok || err != nil {
			t.Fatalf("(%v, %v)", ok, err)
		}
		if s := ft.State(0); s.Exclusive() || s.Shared() != 0 {
			t.Fatalf("latch left held: %#x", uint64(s))
		}
	})
	t.Run("filling frame is waited for", func(t *testing.T) {
		// Holds: an unbound FILLING frame may be waited on for any page.
		_, ft := smallTable(t, 1)
		ft.ExclusiveTryAcquire(0)
		ft.SetFrameState(0, FrameFilling)
		got := make(chan bool, 1)
		go func() {
			ok, _ := ft.waitUnlocked(ctxT(t), 0, bA)
			got <- ok
		}()
		waitFor(t, "waiter parked", func() bool { return ft.State(0).Waiters() })
		ft.Bind(0, bA)
		ft.SetFrameState(0, FrameBound)
		ft.ExclusiveRelease(0)
		if !<-got {
			t.Fatal("wait on a filling frame for its page gave up")
		}
	})
}

// TestTryOnly is the try-only background mode (task 3436 DECISION 4660,
// NOTE 4695 fix 6): a binding-checked acquisition of a held latch fails at
// once with ErrWouldBlock holding nothing; a wait on a FILLING frame still
// waits.
func TestTryOnly(t *testing.T) {
	_, ft := smallTable(t, 1)
	bindFrame(t, ft, 0, bA)
	ctx := TryOnly(ctxT(t))
	if !IsTryOnly(ctx) || IsTryOnly(context.Background()) {
		t.Fatal("IsTryOnly")
	}
	ft.ExclusiveTryAcquire(0)
	within(t, "try-only acquisitions", func() {
		if ok, err := ft.ExclusiveAcquireBound(ctx, 0, bA); ok || !errors.Is(err, ErrWouldBlock) {
			t.Errorf("exclusive: (%v, %v)", ok, err)
		}
		if ok, err := ft.SharedAcquireBound(ctx, 0, bA); ok || !errors.Is(err, ErrWouldBlock) {
			t.Errorf("shared: (%v, %v)", ok, err)
		}
		if err := ft.WaitUnlockedBound(ctx, 0, bA); err != nil {
			t.Errorf("wait: %v", err)
		}
	})
	if s := ft.State(0); s.Shared() != 0 || s.ExclusivePending() || s.Waiters() {
		t.Fatalf("try-only caller left state %#x", uint64(s))
	}
	ft.ExclusiveRelease(0)
	if ok, err := ft.ExclusiveAcquireBound(ctx, 0, bA); !ok || err != nil {
		t.Fatalf("free latch under try-only: (%v, %v)", ok, err)
	}
	ft.ExclusiveRelease(0)

	// A fill is I/O, not a latch hold: try-only still waits for it.
	ft.ExclusiveTryAcquire(0)
	ft.Bind(0, Unbound)
	ft.SetFrameState(0, FrameFilling)
	done := make(chan error, 1)
	go func() { done <- ft.WaitUnlockedBound(ctx, 0, bA) }()
	waitFor(t, "try-only waiter parked on the fill", func() bool { return ft.State(0).Waiters() })
	ft.Bind(0, bA)
	ft.SetFrameState(0, FrameBound)
	ft.ExclusiveRelease(0)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestLatchConcurrency runs optimistic, shared and exclusive sections at the
// published concurrency levels over a few frames. Writers store a pair of
// equal words and bump a plain counter under X; readers must never accept a
// pair that differs, and the counter must equal the exclusive sections run
// (the race detector also watches the counter).
func TestLatchConcurrency(t *testing.T) {
	const frames = 4
	const opsTotal = 1 << 14
	for _, n := range concurrencyLevels {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			a, ft := smallTable(t, frames)
			for f := range uint32(frames) {
				bindFrame(t, ft, f, MakeBinding(1, uint64(f)))
			}
			var counters [frames]int // guarded by the frame's X latch
			var writes [frames]atomic.Int64
			var optimisticFails atomic.Int64
			ctx := ctxT(t)
			per := max(opsTotal/n, 8)
			var wg sync.WaitGroup
			for g := range n {
				wg.Go(func() {
					var pair [2]uint64
					for i := range per {
						f := uint32((g + i) % frames)
						b := MakeBinding(1, uint64(f))
						switch (g + i) % 5 {
						case 0:
							if err := ft.ExclusiveAcquire(ctx, f); err != nil {
								t.Error(err)
								return
							}
							counters[f]++
							v := uint64(counters[f])
							a.StoreWords(f, 0, []uint64{v, v})
							writes[f].Add(1)
							ft.ExclusiveRelease(f)
						case 1:
							if err := ft.SharedAcquire(ctx, f); err != nil {
								t.Error(err)
								return
							}
							a.CopyWords(f, 0, pair[:])
							ft.SharedRelease(f)
							if pair[0] != pair[1] {
								t.Errorf("shared read torn pair %v", pair)
								return
							}
						default:
							for {
								v, ok := ft.OptimisticBegin(f, b)
								if ok {
									a.CopyWords(f, 0, pair[:])
									if ft.Validate(f, v) {
										break
									}
								}
								optimisticFails.Add(1)
								if err := ft.WaitUnlocked(ctx, f); err != nil {
									t.Error(err)
									return
								}
							}
							if pair[0] != pair[1] {
								t.Errorf("validated optimistic read of a torn pair %v", pair)
								return
							}
						}
					}
				})
			}
			wg.Wait()
			for f := range frames {
				if int64(counters[f]) != writes[f].Load() {
					t.Fatalf("frame %d: counter %d, exclusive sections %d (lost update)", f, counters[f], writes[f].Load())
				}
				s := ft.State(uint32(f))
				if s.Exclusive() || s.Shared() != 0 || s.ExclusivePending() || s.Waiters() {
					t.Fatalf("frame %d left latched: %#x", f, uint64(s))
				}
			}
			t.Logf("%d goroutines: %d failed optimistic validations", n, optimisticFails.Load())
		})
	}
}
