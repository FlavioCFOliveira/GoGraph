package mvcc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// wokenSoFar returns how many waiters publications have woken.
func (v *visibleWaiters) wokenSoFar() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.woken
}

// awaitBlocked waits until n callers are blocked in AwaitVisible.
func awaitBlocked(t *testing.T, c *Clock, n int64) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); c.AwaitingVisible() != n; time.Sleep(50 * time.Microsecond) {
		if time.Now().After(end) {
			t.Fatalf("%d callers wait, want %d", c.AwaitingVisible(), n)
		}
	}
}

// TestPublicationWakesOnlyWhoseCommitIsVisible: while callers wait for later commits, a publication
// wakes nobody and allocates nothing. The one that brings the frontier to a floor wakes the callers
// with that floor and no other.
func TestPublicationWakesOnlyWhoseCommitIsVisible(t *testing.T) {
	testfw.Begin(t)
	const quiet = 200 // publications nobody waits for
	var c Clock
	ts := make([]uint64, quiet+2)
	for i := range ts {
		ts[i] = c.NextCommitTS()
	}
	first, second := ts[quiet], ts[quiet+1]
	var done [3]chan error
	for i, floor := range []uint64{first, first, second} {
		done[i] = make(chan error, 1)
		go func() { done[i] <- c.AwaitVisible(context.Background(), floor) }()
	}
	awaitBlocked(t, &c, 3)

	next := 0
	if n := testing.AllocsPerRun(quiet-1, func() { // one more call to warm up
		c.PublishCommitTS(ts[next])
		next++
	}); n != 0 {
		t.Errorf("a publication nobody waits for makes %v allocations, want 0", n)
	}
	if next != quiet {
		t.Fatalf("%d publications, want %d", next, quiet)
	}
	if n := c.waiting.wokenSoFar(); n != 0 || c.AwaitingVisible() != 3 {
		t.Fatalf("%d waiters woken and %d left before any commit they wait for is visible", n, c.AwaitingVisible())
	}

	c.PublishCommitTS(first)
	for _, d := range done[:2] {
		if err := <-d; err != nil {
			t.Fatal(err)
		}
	}
	if n := c.waiting.wokenSoFar(); n != 2 || c.AwaitingVisible() != 1 {
		t.Fatalf("%d waiters woken and %d left after the first of two commits, want 2 and 1", n, c.AwaitingVisible())
	}
	c.PublishCommitTS(second)
	if err := <-done[2]; err != nil {
		t.Fatal(err)
	}
	if c.waiting.lowest.Load() != 0 || c.AwaitingVisible() != 0 {
		t.Errorf("floor %d and %d waiters after the last wait", c.waiting.lowest.Load(), c.AwaitingVisible())
	}
}

// TestAwaitVisibleCancelledLeaves: a cancelled wait leaves the heap, whether it is the lowest or not, and
// the waiters that stay are woken as before.
func TestAwaitVisibleCancelledLeaves(t *testing.T) {
	testfw.Begin(t)
	var c Clock
	const n = 4
	var ts [n]uint64
	var cancels [n]context.CancelFunc
	var out [n]chan error
	for i := range ts {
		ts[i] = c.NextCommitTS()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cancels[i], out[i] = cancel, make(chan error, 1)
		go func() { out[i] <- c.AwaitVisible(ctx, ts[i]) }()
		awaitBlocked(t, &c, int64(i)+1)
	}
	for k, gone := range []int{2, 0} {
		cancels[gone]()
		if err := <-out[gone]; !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled wait returned %v", err)
		}
		low, want := c.waiting.lowest.Load(), ts[k] // first ts[0] is still there, then ts[1] is the lowest
		if low != want || c.AwaitingVisible() != int64(n-1-k) {
			t.Fatalf("after wait %d has left: lowest floor %d, %d waiters, want %d and %d", gone, low, c.AwaitingVisible(), want, n-1-k)
		}
	}
	for _, x := range ts {
		c.PublishCommitTS(x)
	}
	for _, i := range []int{1, 3} {
		if err := <-out[i]; err != nil {
			t.Errorf("wait %d: %v", i, err)
		}
	}
	if got := c.waiting.wokenSoFar(); got != 2 {
		t.Errorf("%d waiters woken, want the 2 that stayed", got)
	}
}

// TestAwaitVisibleLosesNoWakeUp: committers finish their timestamps out of order and wait each for its
// own, some with a context that ends meanwhile. Every wait ends, and none before its commit is visible.
func TestAwaitVisibleLosesNoWakeUp(t *testing.T) {
	env := testfw.Begin(t)
	var c Clock
	const workers = 16
	rounds := testfw.AtLeast(env.Rand(), 400)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var early, cancelled atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range rounds {
				ts := c.NextCommitTS()
				if (i+w)%7 == 0 {
					time.Sleep(time.Microsecond) // others finish before it
				}
				c.PublishCommitTS(ts)
				if (i+w)%5 == 0 {
					short, stop := context.WithTimeout(ctx, time.Duration(i%20)*time.Microsecond)
					if c.AwaitVisible(short, ts) != nil {
						cancelled.Add(1)
					}
					stop()
					continue
				}
				await := c.AwaitVisible
				if i%2 == 0 {
					await = c.AwaitFinishing
				}
				if err := await(ctx, ts); err != nil {
					t.Errorf("worker %d: the wait for %d, frontier %d: %v", w, ts, c.ReadTS(), err)
					return
				}
				if c.ReadTS() < ts {
					early.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if early.Load() != 0 {
		t.Errorf("%d waits ended before the commit was visible", early.Load())
	}
	if c.AwaitingVisible() != 0 || c.waiting.lowest.Load() != 0 || c.InFlightCommits() != 0 {
		t.Errorf("at rest: %d waiters, lowest floor %d, %d commits in flight", c.AwaitingVisible(), c.waiting.lowest.Load(), c.InFlightCommits())
	}
	t.Logf("%d waits cancelled, %d woken", cancelled.Load(), c.waiting.wokenSoFar())
}

// TestAwaitFinishingLooksFirst: a caller that knows the lower commits to be finishing takes no place among the waiters when they
// end soon, and one when they do not. With one processor it does not look, and its context ends it as it
// ends any wait.
func TestAwaitFinishingLooksFirst(t *testing.T) {
	testfw.Begin(t)
	var c Clock
	first, second := c.NextCommitTS(), c.NextCommitTS()
	if c.comesSoon(second, 8) {
		t.Fatal("a commit in flight counts as visible")
	}
	done := make(chan error, 1)
	go func() { done <- c.AwaitFinishing(context.Background(), second) }()
	awaitBlocked(t, &c, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.AwaitFinishing(ctx, second); !errors.Is(err, context.Canceled) {
		t.Errorf("a wait with an ended context: %v", err)
	}
	c.PublishCommitTS(second)
	c.PublishCommitTS(first)
	if err := <-done; err != nil {
		t.Error(err)
	}
	if !c.comesSoon(second, 2) || c.comesSoon(second, 1) {
		t.Error("the frontier is at the floor: want it seen with two processors, and not looked at with one")
	}
	if n := testing.AllocsPerRun(100, func() { _ = c.AwaitFinishing(ctx, second) }); n != 0 {
		t.Errorf("%v allocations for a commit that is visible", n)
	}
}
