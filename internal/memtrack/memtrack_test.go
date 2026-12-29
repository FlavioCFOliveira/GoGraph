package memtrack

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// begin opens a statement and fails the test on a refusal.
func begin(t *testing.T, p *Pool, reserve int64, wait time.Duration, stmtLimit int64) (context.Context, *Stmt) {
	t.Helper()
	ctx, s, err := p.Begin(context.Background(), reserve, wait, stmtLimit)
	if err != nil {
		t.Fatalf("Begin(%d): %v", reserve, err)
	}
	return ctx, s
}

// TestLocal_SlackThenChunks pins the draw schedule: nothing is reported below
// LocalSlack, the first draw is what is held, and every later one is as much as the
// grant so far, up to MaxChunk. An operator that holds little is not granted more
// (rmp #4008).
func TestLocal_SlackThenChunks(t *testing.T) {
	p := NewPool(0)
	_, s := begin(t, p, 0, 0, 0)
	var l Local
	l.Bind(s)

	if err := l.Grow(LocalSlack); err != nil {
		t.Fatal(err)
	}
	if got := p.Used(); got != 0 {
		t.Fatalf("pool used after slack = %d, want 0", got)
	}
	if err := l.Grow(1); err != nil {
		t.Fatal(err)
	}
	want := LocalSlack + 1
	if got := s.Used(); got != want {
		t.Fatalf("first grant = %d, want %d", got, want)
	}
	for next := want; ; next = min(next*2, MaxChunk) {
		if err := l.Grow(l.granted - l.used + 1); err != nil {
			t.Fatal(err)
		}
		want += next
		if got := s.Used(); got != want {
			t.Fatalf("grant total = %d, want %d", got, want)
		}
		if next == MaxChunk {
			break
		}
	}
	if err := l.Grow(l.granted - l.used + 1); err != nil {
		t.Fatal(err)
	}
	if got := s.Used() - want; got != MaxChunk {
		t.Fatalf("grant after the cap = %d, want %d", got, MaxChunk)
	}
	l.Close()
	if got := s.Used(); got != 0 {
		t.Fatalf("statement used after Local.Close = %d, want 0", got)
	}
	s.Close()
	if got := p.Used(); got != 0 {
		t.Fatalf("pool used after Stmt.Close = %d, want 0", got)
	}
}

// TestStmt_Refusals covers both refusals, their precedence, and the fall-back
// from a chunk to the exact need near a bound.
func TestStmt_Refusals(t *testing.T) {
	const limit = 256 << 10
	for _, tc := range []struct {
		name      string
		poolLimit int64
		stmtLimit int64
		grow      int64
		want      error
	}{
		{"statement limit", 0, limit, limit + 1, ErrStatementExceeded},
		{"pool limit", limit, 0, limit + 1, ErrPoolExhausted},
		{"statement limit is the tighter", limit, limit / 2, limit / 2 * 3, ErrStatementExceeded},
		{"exact need fits under a chunk-sized bound", 0, LocalSlack + 100, LocalSlack + 100, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPool(tc.poolLimit)
			_, s := begin(t, p, 0, 0, tc.stmtLimit)
			defer s.Close()
			var l Local
			l.Bind(s)
			defer l.Close()
			err := l.Grow(tc.grow)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("Grow(%d) = %v, want %v", tc.grow, err, tc.want)
			}
			if tc.want != nil && !errors.Is(s.Refused(), tc.want) {
				t.Fatalf("Refused() = %v, want %v", s.Refused(), tc.want)
			}
			if lim := p.Limit(); lim > 0 && p.Used() > lim {
				t.Fatalf("pool used %d over limit %d", p.Used(), lim)
			}
		})
	}
}

// TestLocal_Unbound never reports and never fails.
func TestLocal_Unbound(t *testing.T) {
	var l Local
	l.Bind(nil)
	if l.Active() {
		t.Fatal("unbound Local reports Active")
	}
	if err := l.Grow(1 << 40); err != nil {
		t.Fatalf("unbound Grow: %v", err)
	}
	l.Shrink(1 << 40)
	l.Close()
}

// TestStmt_AdmissionFloor keeps the admission reservation until Close, and
// returns growth above it as Locals close.
func TestStmt_AdmissionFloor(t *testing.T) {
	p := NewPool(64 << 20)
	ctx, s := begin(t, p, 4<<20, 0, 0)
	if FromContext(ctx) != s {
		t.Fatal("FromContext does not return the statement")
	}
	if got := p.Used(); got != 4<<20 {
		t.Fatalf("pool used after admission = %d, want %d", got, 4<<20)
	}
	var l Local
	l.Bind(s)
	if err := l.Grow(6 << 20); err != nil {
		t.Fatal(err)
	}
	if got := p.Used(); got < 6<<20 {
		t.Fatalf("pool used %d below the grant", got)
	}
	l.Close()
	if got := p.Used(); got != 4<<20 {
		t.Fatalf("pool used after Local.Close = %d, want the floor %d", got, 4<<20)
	}
	s.Close()
	s.Close() // idempotent
	if got := p.Used(); got != 0 {
		t.Fatalf("pool used after Close = %d, want 0", got)
	}
	if err := l.Grow(MaxChunk * 4); err != nil {
		t.Fatalf("Grow after the statement closed: %v", err)
	}
	l.Close()
	if got := p.Used(); got != 0 {
		t.Fatalf("pool used after a post-close draw = %d, want 0", got)
	}
}

// TestPool_Admission covers the fast path, the fail-fast wait, the timeout, the
// context end, and FIFO order with a blocked head.
func TestPool_Admission(t *testing.T) {
	const limit = 10 << 20
	t.Run("fail fast", func(t *testing.T) {
		p := NewPool(limit)
		_, hold := begin(t, p, limit, 0, 0)
		defer hold.Close()
		if _, _, err := p.Begin(context.Background(), 1<<20, -1, 0); !errors.Is(err, ErrPoolExhausted) {
			t.Fatalf("Begin with a negative wait = %v, want ErrPoolExhausted", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		p := NewPool(limit)
		_, hold := begin(t, p, limit, 0, 0)
		defer hold.Close()
		start := time.Now()
		if _, _, err := p.Begin(context.Background(), 1<<20, 20*time.Millisecond, 0); !errors.Is(err, ErrPoolExhausted) {
			t.Fatalf("Begin = %v, want ErrPoolExhausted", err)
		}
		if d := time.Since(start); d < 20*time.Millisecond {
			t.Fatalf("timed out after %v, before the 20ms wait", d)
		}
		if p.Waiting() != 0 {
			t.Fatalf("waiter left queued: %d", p.Waiting())
		}
	})
	t.Run("context", func(t *testing.T) {
		p := NewPool(limit)
		_, hold := begin(t, p, limit, 0, 0)
		defer hold.Close()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for p.Waiting() == 0 {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		if _, _, err := p.Begin(ctx, 1<<20, time.Minute, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("Begin = %v, want context.Canceled", err)
		}
		if p.Waiting() != 0 || p.Used() != limit {
			t.Fatalf("after cancel: waiting %d used %d", p.Waiting(), p.Used())
		}
	})
	t.Run("fifo", func(t *testing.T) {
		p := NewPool(limit)
		_, hold8 := begin(t, p, 8<<20, 0, 0)
		_, hold2 := begin(t, p, 2<<20, 0, 0)
		var wg sync.WaitGroup
		// The 8 MiB head queues first; the 1 MiB ones behind it must not pass
		// it when 2 MiB are freed, although they would fit.
		for i, n := range []int64{8 << 20, 1 << 20, 1 << 20} {
			wg.Add(1)
			go func(n int64) {
				defer wg.Done()
				_, s, err := p.Begin(context.Background(), n, time.Minute, 0)
				if err != nil {
					t.Errorf("Begin(%d): %v", n, err)
					return
				}
				s.Close()
			}(n)
			for p.Waiting() != int64(i+1) {
				time.Sleep(time.Millisecond)
			}
		}
		hold2.Close()
		if w, u := p.Waiting(), p.Used(); w != 3 || u != 8<<20 {
			t.Fatalf("after freeing 2 MiB: waiting %d used %d, want 3 waiting behind the head and 8 MiB used", w, u)
		}
		hold8.Close()
		wg.Wait()
		if p.Used() != 0 || p.Waiting() != 0 {
			t.Fatalf("after all closed: used %d waiting %d", p.Used(), p.Waiting())
		}
	})
	t.Run("clamped to the limits", func(t *testing.T) {
		p := NewPool(limit)
		_, s := begin(t, p, 4*limit, 0, 0)
		if p.Used() != limit {
			t.Fatalf("reservation %d, want it clamped to the limit %d", p.Used(), limit)
		}
		s.Close()
		_, s = begin(t, p, limit, 0, 1<<20)
		if p.Used() != 1<<20 {
			t.Fatalf("reservation %d, want it clamped to the statement limit", p.Used())
		}
		s.Close()
	})
	t.Run("tracking only never waits", func(t *testing.T) {
		p := NewPool(0)
		_, s := begin(t, p, 1<<40, -1, 0)
		if p.Used() != 0 {
			t.Fatalf("a tracking-only pool reserved %d at admission", p.Used())
		}
		s.Close()
	})
}

// TestPool_ConcurrentBounded runs many statements whose Locals grow and close
// concurrently against an enforced pool: the pool never exceeds its limit
// (checked by every refusal path's CAS), every refusal is typed, and every byte
// comes back.
func TestPool_ConcurrentBounded(t *testing.T) {
	const limit = 16 << 20
	p := NewPool(limit)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var peak int64
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, s, err := p.Begin(context.Background(), int64(g%4)<<20, 50*time.Millisecond, 0)
				if err != nil {
					if !errors.Is(err, ErrPoolExhausted) {
						t.Errorf("Begin: %v", err)
					}
					continue
				}
				var ls [3]Local
				for j := range ls {
					ls[j].Bind(s)
				}
				for k := 0; k < 40; k++ {
					if err := ls[k%3].Grow(64 << 10); err != nil {
						if !errors.Is(err, ErrPoolExhausted) {
							t.Errorf("Grow: %v", err)
						}
						break
					}
					mu.Lock()
					peak = max(peak, p.Used())
					mu.Unlock()
				}
				for j := range ls {
					ls[j].Close()
				}
				s.Close()
			}
		}(g)
	}
	wg.Wait()
	if peak > limit {
		t.Fatalf("pool peaked at %d over its limit %d", peak, limit)
	}
	if p.Used() != 0 || p.Waiting() != 0 {
		t.Fatalf("after all statements: used %d waiting %d", p.Used(), p.Waiting())
	}
}

// TestProperty_UsedReturnsToZero: for any interleaving of statements and Locals
// growing, shrinking and closing, the pool's used equals the sum of the open
// statements' reservations, each reservation covers its statement's grants and
// stays within an enforced limit, and everything returns to zero once every
// statement is closed.
func TestProperty_UsedReturnsToZero(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		limit := rapid.SampledFrom([]int64{0, 2 << 20, 32 << 20}).Draw(rt, "limit")
		p := NewPool(limit)
		type st struct {
			s  *Stmt
			ls []*Local
		}
		var open []*st
		steps := rapid.IntRange(1, 200).Draw(rt, "steps")
		for i := 0; i < steps; i++ {
			switch op := rapid.IntRange(0, 4).Draw(rt, "op"); {
			case op == 0 || len(open) == 0:
				reserve := rapid.Int64Range(0, 4<<20).Draw(rt, "reserve")
				stmtLimit := rapid.SampledFrom([]int64{0, 1 << 20, 8 << 20}).Draw(rt, "stmtLimit")
				_, s, err := p.Begin(context.Background(), reserve, -1, stmtLimit)
				if err != nil {
					if !errors.Is(err, ErrPoolExhausted) {
						rt.Fatalf("Begin: %v", err)
					}
					continue
				}
				open = append(open, &st{s: s})
			case op == 1:
				x := open[rapid.IntRange(0, len(open)-1).Draw(rt, "stmt")]
				l := &Local{}
				l.Bind(x.s)
				x.ls = append(x.ls, l)
			case op == 2:
				x := open[rapid.IntRange(0, len(open)-1).Draw(rt, "stmt")]
				if len(x.ls) == 0 {
					continue
				}
				l := x.ls[rapid.IntRange(0, len(x.ls)-1).Draw(rt, "local")]
				n := rapid.Int64Range(0, 3<<20).Draw(rt, "n")
				if err := l.Grow(n); err != nil && !errors.Is(err, ErrPoolExhausted) && !errors.Is(err, ErrStatementExceeded) {
					rt.Fatalf("Grow: %v", err)
				}
				if rapid.Bool().Draw(rt, "shrink") {
					l.Shrink(min(n, l.Used()))
				}
			case op == 3:
				x := open[rapid.IntRange(0, len(open)-1).Draw(rt, "stmt")]
				if len(x.ls) > 0 {
					x.ls[0].Close()
					x.ls = x.ls[1:]
				}
			default:
				k := rapid.IntRange(0, len(open)-1).Draw(rt, "close")
				open[k].s.Close()
				open = append(open[:k], open[k+1:]...)
			}
			var sum int64
			for _, x := range open {
				x.s.mu.Lock()
				if x.s.reserved < x.s.used || x.s.reserved < x.s.floor {
					rt.Fatalf("reservation %d below used %d or floor %d", x.s.reserved, x.s.used, x.s.floor)
				}
				if x.s.limit > 0 && x.s.used > x.s.limit {
					rt.Fatalf("statement used %d over its limit %d", x.s.used, x.s.limit)
				}
				sum += x.s.reserved
				x.s.mu.Unlock()
			}
			if got := p.Used(); got != sum {
				rt.Fatalf("pool used %d, open reservations sum to %d", got, sum)
			}
			if limit > 0 && p.Used() > limit {
				rt.Fatalf("pool used %d over its limit %d", p.Used(), limit)
			}
		}
		for _, x := range open {
			for _, l := range x.ls {
				l.Close()
			}
			x.s.Close()
		}
		if got := p.Used(); got != 0 {
			rt.Fatalf("pool used after closing everything = %d, want 0", got)
		}
	})
}

// TestStmt_ManySmallLocals: operators that hold little share the limit of their
// statement by what they hold (rmp #4008).
func TestStmt_ManySmallLocals(t *testing.T) {
	testfw.Begin(t)
	const locals, held = 1000, LocalSlack + 1
	_, s := begin(t, NewPool(0), 0, 0, locals*held)
	defer s.Close()
	ls := make([]Local, locals)
	for i := range ls {
		ls[i].Bind(s)
		if err := ls[i].Grow(held); err != nil {
			t.Fatalf("operator %d of %d: %v, with %d bytes granted of %d", i, locals, err, s.Used(), locals*held)
		}
	}
}
