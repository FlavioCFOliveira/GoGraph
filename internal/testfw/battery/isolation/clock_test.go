package isolation_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/internal/waitstate"
)

// fakeWaiter is the model of one timer or ticker of a clock.Fake.
type fakeWaiter struct {
	timer   clock.Timer  // nil for a ticker
	ticker  clock.Ticker // nil for a timer
	next    time.Time    // the next deadline
	period  time.Duration
	stopped bool
	// pending is the value the channel holds (zero when empty): the deadline
	// of the first undelivered fire, since a full channel drops later ones.
	pending time.Time
}

func (w *fakeWaiter) ch() <-chan time.Time {
	if w.timer != nil {
		return w.timer.C()
	}
	return w.ticker.C()
}

// advance applies the documented firing rule up to now: every deadline at or
// before now fires in order; a timer stops after its fire, a ticker moves on
// by its period; a fire into a full channel is dropped.
func (w *fakeWaiter) advance(now time.Time) {
	for !w.stopped && !w.next.After(now) {
		if w.pending.IsZero() {
			w.pending = w.next
		}
		if w.period == 0 {
			w.stopped = true
			break
		}
		w.next = w.next.Add(w.period)
	}
}

// TestFakeClockTruthTable drives a clock.Fake with random Advance, Set,
// NewTimer, NewTicker, After, Stop and drain calls and checks after every call
// that each channel holds exactly the documented fire (value = the deadline,
// one pending fire at most, a stopped waiter never fires), that Stop reports
// whether it stopped a timer before its fire, that Now, Since and Until agree,
// that a negative Advance and a backward Set do nothing, and that NewTicker
// panics on a non-positive period.
func TestFakeClockTruthTable(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	start := time.Unix(1_700_000_000, 0).UTC()
	f := clock.NewFake(start)
	now := start
	var ws []*fakeWaiter
	dur := func() time.Duration { return time.Duration(testfw.IntBetween(r, 1, 50)) * time.Millisecond }
	for step := range testfw.AtLeast(r, 3000) {
		switch op := r.IntN(12); {
		case op < 3:
			d := time.Duration(r.IntN(120)-10) * time.Millisecond
			f.Advance(d)
			now = now.Add(max(d, 0))
		case op < 4:
			target := now.Add(time.Duration(r.IntN(160)-40) * time.Millisecond)
			f.Set(target)
			if target.After(now) {
				now = target
			}
		case op < 6 && len(ws) < 64:
			d := dur()
			ws = append(ws, &fakeWaiter{timer: f.NewTimer(d), next: now.Add(d)})
		case op < 7 && len(ws) < 64:
			d := dur()
			ws = append(ws, &fakeWaiter{ticker: f.NewTicker(d), next: now.Add(d), period: d})
		case op < 8 && len(ws) < 64:
			d := dur()
			ch := f.After(d)
			w := &fakeWaiter{next: now.Add(d)}
			ws = append(ws, w)
			w.timer = afterTimer{ch}
		case op < 9 && len(ws) > 0:
			w := ws[r.IntN(len(ws))]
			switch {
			case w.ticker != nil:
				w.ticker.Stop()
				w.stopped = true
			case isAfter(w.timer):
			default:
				want := !w.stopped
				if got := w.timer.Stop(); got != want {
					t.Fatalf("step %d: Timer.Stop() = %t, want %t", step, got, want)
				}
				w.stopped = true
			}
		case op < 10:
			func() {
				defer func() {
					if recover() == nil {
						t.Fatalf("step %d: NewTicker with a non-positive period did not panic", step)
					}
				}()
				f.NewTicker(-time.Duration(r.IntN(3)))
			}()
		default:
			// drain: receive every pending value, checking it.
		}
		for i, w := range ws {
			w.advance(now)
			select {
			case got := <-w.ch():
				if w.pending.IsZero() || !got.Equal(w.pending) {
					t.Fatalf("step %d: waiter %d delivered %v, want %v (pending=%t)", step, i, got, w.pending, !w.pending.IsZero())
				}
				w.pending = time.Time{}
			default:
				if !w.pending.IsZero() {
					t.Fatalf("step %d: waiter %d holds no fire, want one at %v", step, i, w.pending)
				}
			}
		}
		if got := f.Now(); !got.Equal(now) {
			t.Fatalf("step %d: Now() = %v, want %v", step, got, now)
		}
		probe := start.Add(time.Duration(r.IntN(1000)) * time.Millisecond)
		if got, want := f.Since(probe), now.Sub(probe); got != want {
			t.Fatalf("step %d: Since = %v, want %v", step, got, want)
		}
		if got, want := f.Until(probe), probe.Sub(now); got != want {
			t.Fatalf("step %d: Until = %v, want %v", step, got, want)
		}
	}
}

// afterTimer adapts the channel of clock.Fake.After to clock.Timer for the
// model; it cannot be stopped.
type afterTimer struct{ c <-chan time.Time }

func (a afterTimer) C() <-chan time.Time { return a.c }
func (afterTimer) Stop() bool            { return false }

func isAfter(t clock.Timer) bool { _, ok := t.(afterTimer); return ok }

// TestFakeClockConcurrent: clock.Fake is safe for concurrent use. Goroutines
// create timers, read the time and advance it at once; time never goes
// backwards for a reader, and every timer fires once the clock passed its
// deadline.
func TestFakeClockConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	f := clock.NewFake(time.Unix(0, 0))
	worker := func(_ context.Context, g *stress.Goroutine) error {
		last := f.Now()
		for range g.Ops {
			switch g.Rand.IntN(3) {
			case 0:
				f.Advance(time.Duration(g.Rand.IntN(5)) * time.Millisecond)
			case 1:
				tm := f.NewTimer(time.Duration(testfw.IntBetween(g.Rand, 1, 5)) * time.Millisecond)
				f.Advance(5 * time.Millisecond)
				select {
				case <-tm.C():
				default:
					return fmt.Errorf("a timer did not fire after the clock passed its deadline")
				}
			default:
				n := f.Now()
				if n.Before(last) {
					return fmt.Errorf("Now went backwards: %v after %v", n, last)
				}
				last = n
			}
		}
		return nil
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(env.Rand(), 2000), Levels: stress.Levels(env)})
}

// TestRealClock: clock.Real mirrors the time package.
func TestRealClock(t *testing.T) {
	testfw.Begin(t)
	c := clock.Real()
	before := time.Now()
	n := c.Now()
	if n.Before(before) || c.Since(before) < 0 || c.Until(before) > 0 {
		t.Fatalf("Real: Now %v, Since %v, Until %v against %v", n, c.Since(before), c.Until(before), before)
	}
	tm := c.NewTimer(time.Millisecond)
	select {
	case <-tm.C():
	case <-time.After(10 * time.Second):
		t.Fatal("a 1 ms Real timer did not fire within 10 s")
	}
	if tm.Stop() {
		t.Fatal("Stop of a fired Real timer reported true")
	}
	tk := c.NewTicker(time.Millisecond)
	defer tk.Stop()
	select {
	case <-tk.C():
	case <-time.After(10 * time.Second):
		t.Fatal("a 1 ms Real ticker did not tick within 10 s")
	}
}

// TestWaitstateTruthTable checks waitstate.From against its documentation on
// random deadline pairs: the session is returned unless the context carries
// none, or the context's deadline is tighter than the session's own (a
// session without one has an infinite own deadline). Blocked follows Park's
// predicate and Unpark.
func TestWaitstateTruthTable(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	base := context.Background()
	if waitstate.From(base) != nil {
		t.Fatal("From of a context without a session is not nil")
	}
	for i := range testfw.AtLeast(r, 200) {
		var s waitstate.Session
		ctx := base
		var own time.Time
		var cancels []context.CancelFunc
		if r.IntN(3) != 0 {
			own = time.Now().Add(time.Duration(testfw.IntBetween(r, 1, 1000)) * time.Hour)
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, own)
			cancels = append(cancels, cancel)
		}
		ctx = waitstate.NewContext(ctx, &s)
		derived := ctx
		var d time.Time
		if r.IntN(3) != 0 {
			d = time.Now().Add(time.Duration(testfw.IntBetween(r, 1, 1000)) * time.Hour)
			if !own.IsZero() && r.IntN(4) == 0 {
				d = own // equal deadlines are not tighter
			}
			var cancel context.CancelFunc
			derived, cancel = context.WithDeadline(ctx, d)
			cancels = append(cancels, cancel)
		}
		eff, hasEff := derived.Deadline()
		want := !hasEff || (!own.IsZero() && !eff.Before(own))
		got := waitstate.From(derived)
		if (got == &s) != want || (got != nil && got != &s) {
			t.Fatalf("row %d: own deadline %v, context deadline %v: From = %p, want session=%t", i, own, d, got, want)
		}
		if s.Blocked() {
			t.Fatalf("row %d: a fresh session reports Blocked", i)
		}
		held := r.IntN(2) == 0
		s.Park(func() bool { return held })
		if s.Blocked() != held {
			t.Fatalf("row %d: Blocked() = %t after Park with a predicate reporting %t", i, s.Blocked(), held)
		}
		s.Unpark()
		if s.Blocked() {
			t.Fatalf("row %d: Blocked() after Unpark", i)
		}
		for _, c := range cancels {
			c()
		}
	}
}

// TestWaitstateConcurrent: the session's goroutine parks and unparks while
// other goroutines poll Blocked (the harness side), checked by the race
// detector; Blocked reports true only through a predicate that reported true,
// and false after the final Unpark.
func TestWaitstateConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	var s waitstate.Session
	var held atomic.Bool
	var trueReports, blockedTrue atomic.Int64
	pred := func() bool {
		h := held.Load()
		if h {
			trueReports.Add(1)
		}
		return h
	}
	parker := func(_ context.Context, g *stress.Goroutine) error {
		if g.Index != 0 {
			for range g.Ops {
				if s.Blocked() {
					blockedTrue.Add(1)
				}
			}
			return nil
		}
		for range g.Ops {
			held.Store(true)
			s.Park(pred)
			held.Store(false)
			s.Unpark()
		}
		return nil
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{parker}, Ops: testfw.AtLeast(env.Rand(), 4000), Levels: stress.Levels(env)})
	if s.Blocked() {
		t.Fatal("Blocked() after the final Unpark")
	}
	if b, p := blockedTrue.Load(), trueReports.Load(); b > p {
		t.Fatalf("Blocked() reported true %d times, the predicate only %d", b, p)
	}
}
