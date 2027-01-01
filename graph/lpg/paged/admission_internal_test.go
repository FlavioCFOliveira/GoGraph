package paged

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// queued returns the number of waiters of a.
func (a *admission) queued() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.waiters.Len()
}

// waitQueued polls until a has n waiters.
func waitQueued(t *testing.T, a *admission, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for a.queued() != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d waiters, want %d", a.queued(), n)
		}
		time.Sleep(100 * time.Microsecond)
	}
}

func TestAdmissionLimit(t *testing.T) {
	t.Parallel()
	a := newAdmission(3)
	ctx := t.Context()
	for range 3 {
		if err := a.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.held(); got != 3 {
		t.Fatalf("held %d, want 3", got)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := a.acquire(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire past the limit: %v, want DeadlineExceeded", err)
	}
	if got, q := a.held(), a.queued(); got != 3 || q != 0 {
		t.Fatalf("after a timed-out waiter: held %d queued %d, want 3 and 0", got, q)
	}
	for range 3 {
		a.release()
	}
	if got := a.held(); got != 0 {
		t.Fatalf("held %d after releases, want 0", got)
	}
	if newAdmission(0).limit != 1 {
		t.Fatal("a zero limit must become 1")
	}
}

func TestAdmissionFIFO(t *testing.T) {
	t.Parallel()
	const waiters = 6
	a := newAdmission(1)
	ctx := t.Context()
	if err := a.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	order := make(chan int, waiters)
	var wg sync.WaitGroup
	for i := range waiters {
		wg.Go(func() {
			if err := a.acquire(ctx); err != nil {
				t.Error(err)
				return
			}
			order <- i
			a.release()
		})
		waitQueued(t, a, i+1) // waiter i is queued before waiter i+1 starts
	}
	a.release()
	wg.Wait()
	close(order)
	want := 0
	for got := range order {
		if got != want {
			t.Fatalf("waiter %d admitted in position %d: not first in, first out", got, want)
		}
		want++
	}
	if want != waiters || a.held() != 0 {
		t.Fatalf("%d admitted, held %d; want %d and 0", want, a.held(), waiters)
	}
}

func TestAdmissionCancelledWaiterLeavesQueue(t *testing.T) {
	t.Parallel()
	a := newAdmission(1)
	if err := a.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { errc <- a.acquire(ctx) }()
	waitQueued(t, a, 1)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v, want Canceled", err)
	}
	if q := a.queued(); q != 0 {
		t.Fatalf("%d waiters left after cancel, want 0", q)
	}
	a.release()
	if got := a.held(); got != 0 {
		t.Fatalf("held %d, want 0: the cancelled waiter kept a slot", got)
	}
}

// TestAdmissionCancelRacingRelease cancels waiters while slots are released
// to them: a waiter granted as its context ends hands the slot on, so no slot
// is lost or duplicated.
func TestAdmissionCancelRacingRelease(t *testing.T) {
	t.Parallel()
	a := newAdmission(2)
	for range 200 {
		if err := a.acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := a.acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		errc := make(chan error, 1)
		go func() { errc <- a.acquire(ctx) }()
		waitQueued(t, a, 1)
		go cancel()
		a.release()
		if err := <-errc; err == nil {
			a.release() // admitted before the cancel
		}
		a.release()
		if got, q := a.held(), a.queued(); got != 0 || q != 0 {
			t.Fatalf("held %d queued %d, want 0 and 0", got, q)
		}
	}
}

// panickingDone is a context whose Done panics.
type panickingDone struct{ context.Context } //nolint:containedctx // it is a context

func (panickingDone) Done() <-chan struct{} { panic("context panic") }

// TestAdmissionContextPanic: a writer whose context panics while it would wait
// leaves no waiter behind; the next slot would go to it and be lost (rmp #3969).
func TestAdmissionContextPanic(t *testing.T) {
	testfw.Begin(t)
	a := newAdmission(1)
	if err := a.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic: the writer did not wait")
			}
		}()
		_ = a.acquire(panickingDone{t.Context()})
	}()
	a.release()
	if h, q := a.held(), a.queued(); h != 0 || q != 0 {
		t.Errorf("held %d queued %d after the release, want 0 and 0", h, q)
	}
}

// TestAdmissionRefusesWhenNothingEnds: a writer waits for as long as slots are given
// back, and is refused once none has been for the bound; the queue goes on without it
// (rmp #4013). Before, it waited until its context ended.
func TestAdmissionRefusesWhenNothingEnds(t *testing.T) {
	testfw.Begin(t)
	synctest.Test(t, func(t *testing.T) {
		const waiters = 3
		a := newAdmission(1)
		if err := a.acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		type result struct {
			n     int
			err   error
			after time.Duration
		}
		start := time.Now()
		results := make(chan result, waiters)
		for n := range waiters {
			go func() {
				err := a.acquire(context.Background())
				results <- result{n, err, time.Since(start)}
			}()
			synctest.Wait() // one after the other: the queue is in order
		}
		// The holder ends a little before the bound, and the first waiter after it.
		const step = DefaultAdmissionWait - time.Second
		time.Sleep(step)
		a.release()
		if r := <-results; r.n != 0 || r.err != nil {
			t.Fatalf("first grant: %+v, want the oldest waiter", r)
		}
		if a.refusing() {
			t.Error("refusing while transactions end")
		}
		time.Sleep(step)
		a.release()
		if r := <-results; r.n != 1 || r.err != nil {
			t.Fatalf("second grant: %+v, want the next waiter", r)
		}
		// Nothing ends any more: the last waiter is refused, within twice the bound.
		r := <-results
		if !errors.Is(r.err, ErrNoWriteSlot) {
			t.Fatalf("last waiter: %+v, want ErrNoWriteSlot", r)
		}
		if waited := r.after - 2*step; waited < 0 || waited > 2*DefaultAdmissionWait {
			t.Errorf("refused %v after the last transaction ended, want at most %v", waited, 2*DefaultAdmissionWait)
		}
		if !a.refusing() || a.held() != 1 || a.queued() != 0 {
			t.Errorf("after the refusal: refusing %t, held %d, queued %d; want true, 1, 0", a.refusing(), a.held(), a.queued())
		}
		a.release()
		if a.refusing() {
			t.Error("still refusing with a free slot")
		}
		if err := a.acquire(context.Background()); err != nil {
			t.Errorf("acquire after the release: %v", err)
		}
	})
}

// TestAdmissionNewcomerPassesNoWaiter: a slot that is given back while a writer waits goes to that writer, also when a
// newcomer comes between the two steps of the release.
func TestAdmissionNewcomerPassesNoWaiter(t *testing.T) {
	testfw.Begin(t)
	a := newAdmission(1)
	if err := a.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- a.acquire(t.Context()) }()
	waitQueued(t, a, 1)
	a.mu.Lock() // the first step of release, and the second held up
	a.slots.Add(slotBack)
	if a.tryAcquire() {
		t.Error("a newcomer took the slot of a writer that waits")
	}
	a.grantLocked()
	a.mu.Unlock()
	if err := <-got; err != nil {
		t.Error(err)
	}
	a.release()
}

// TestAdmissionLosesNoSlot: a writer queues at the same moment as the only slot is given back, again and again, and nobody
// gives one back afterwards. It gets the slot every time. It slept beside a free slot if it looked for
// one before it was counted as waiting.
func TestAdmissionLosesNoSlot(t *testing.T) {
	testfw.Begin(t)
	a := newAdmission(1)
	a.wait = 2 * time.Second // a writer that is left behind is refused then
	var at [2]atomic.Int64   // the round each of the two has come to
	meet := func(i int, n int64) {
		at[i].Store(n)
		for at[1-i].Load() < n {
			runtime.Gosched()
		}
	}
	const rounds = 300000
	bad := make(chan error, 1)
	go func() {
		for n := int64(1); n <= rounds; n++ {
			meet(1, 2*n)
			if err := a.queue(context.Background(), nil); err != nil {
				bad <- fmt.Errorf("round %d: %w, with %d slots free", n, err, a.free())
				at[1].Store(1 << 62)
				return
			}
			a.slots.Add(1) // back, without the count of a release
			meet(1, 2*n+1)
		}
		bad <- nil
	}()
	for n := int64(1); n <= rounds && at[1].Load() < 1<<62; n++ {
		if !a.take() {
			t.Error("the slot is not back")
			break
		}
		meet(0, 2*n)
		a.release()
		meet(0, 2*n+1)
	}
	at[0].Store(1 << 62)
	if err := <-bad; err != nil {
		t.Error(err)
	}
}
