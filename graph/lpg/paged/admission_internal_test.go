package paged

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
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
