package isolation_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// visibleOracle is the definition of mvcc.Visible (graph/mvcc/mvcc.go, the
// timestamp space of the package documentation): a reader sees its own
// uncommitted work, a committed change at or before its start, and nothing
// else.
func visibleOracle(ts, startTS, txID uint64) bool {
	if ts == txID {
		return true
	}
	return ts < mvcc.TxIDBase && ts <= startTS
}

// conflictsOracle is the definition of mvcc.Conflicts: an object with no
// recorded version never conflicts; otherwise a version the writer could not
// have read is one it must not overwrite.
func conflictsOracle(head, startTS, txID uint64) bool {
	return head != 0 && !visibleOracle(head, startTS, txID)
}

// drawTS draws a timestamp biased to the boundaries of the timestamp space
// around startTS and txID.
func drawTS(r *rand.Rand, startTS, txID uint64) uint64 {
	switch r.IntN(10) {
	case 0:
		return 0
	case 1:
		return startTS
	case 2:
		return startTS + 1
	case 3:
		return mvcc.TxIDBase - 1
	case 4:
		return mvcc.TxIDBase
	case 5:
		return mvcc.AbortedTS
	case 6:
		return txID
	case 7:
		return txID ^ mvcc.ImplicitTxBit // the own sequence with other flag bits
	case 8:
		return mvcc.TxIDBase + r.Uint64N(mvcc.AbortedTS-mvcc.TxIDBase)
	default:
		return r.Uint64N(mvcc.TxIDBase)
	}
}

// TestVisibleConflictsTruthTable checks mvcc.Visible and mvcc.Conflicts
// against their definition on the boundary rows and on random timestamps:
// committed (< TxIDBase), in flight (>= TxIDBase, own or another's), and
// AbortedTS.
func TestVisibleConflictsTruthTable(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const start = 100
	own := mvcc.MakeTxID(3, 7, 0)
	rows := []struct {
		name               string
		ts, startTS, txID  uint64
		visible, conflicts bool
	}{
		{"never written", 0, start, own, true, false},
		{"committed before start", start - 1, start, own, true, false},
		{"committed at start", start, start, own, true, false},
		{"committed after start", start + 1, start, own, false, true},
		{"largest commit ts", mvcc.TxIDBase - 1, start, own, false, true},
		{"own in-flight write", own, start, own, true, false},
		{"other in-flight write", own + 1, start, own, false, true},
		{"own sequence, other flags", own | mvcc.BoundedTxBit, start, own, false, true},
		{"aborted", mvcc.AbortedTS, start, own, false, true},
		{"reader that has not written", own, start, 0, false, true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			testfw.Begin(t)
			if got := mvcc.Visible(row.ts, row.startTS, row.txID); got != row.visible {
				t.Errorf("Visible(%#x, %d, %#x) = %t, want %t", row.ts, row.startTS, row.txID, got, row.visible)
			}
			if got := mvcc.Conflicts(row.ts, row.startTS, row.txID); got != row.conflicts {
				t.Errorf("Conflicts(%#x, %d, %#x) = %t, want %t", row.ts, row.startTS, row.txID, got, row.conflicts)
			}
		})
	}
	for range testfw.AtLeast(r, 20000) {
		startTS := r.Uint64N(mvcc.TxIDBase)
		txID := uint64(0)
		if r.IntN(4) != 0 {
			txID = mvcc.MakeTxID(r.IntN(1<<mvcc.TxStreamBits), r.Uint64N(1<<40)+1, 0)
		}
		ts := drawTS(r, startTS, txID)
		if got, want := mvcc.Visible(ts, startTS, txID), visibleOracle(ts, startTS, txID); got != want {
			t.Fatalf("Visible(%#x, %d, %#x) = %t, want %t", ts, startTS, txID, got, want)
		}
		if got, want := mvcc.Conflicts(ts, startTS, txID), conflictsOracle(ts, startTS, txID); got != want {
			t.Fatalf("Conflicts(%#x, %d, %#x) = %t, want %t", ts, startTS, txID, got, want)
		}
	}
}

// TestClockFrontier: goroutines allocate commit timestamps and publish them
// out of allocation order while others sample the frontier. Every sample is
// monotone per sampler, never above the allocated high-water, and every
// timestamp at or below it was published (the contiguous frontier of
// mvcc.Clock.ReadTS). After the run the frontier equals the high-water.
func TestClockFrontier(t *testing.T) {
	env := testfw.Begin(t)
	for _, level := range stress.Levels(env) {
		var c mvcc.Clock
		ops := testfw.AtLeast(env.Rand(), 4000)
		published := make([]atomic.Bool, ops+2)
		worker := func(_ context.Context, g *stress.Goroutine) error {
			var last uint64
			for range g.Ops {
				if g.Stopped() {
					return nil
				}
				if g.Rand.IntN(5) < 3 {
					ts := c.NextCommitTS()
					if ts == 0 || ts >= uint64(len(published)) {
						return fmt.Errorf("NextCommitTS returned %d, outside [1, %d)", ts, len(published))
					}
					if g.Rand.IntN(4) == 0 {
						time.Sleep(time.Duration(g.Rand.IntN(20)) * time.Microsecond)
					}
					published[ts].Store(true)
					c.PublishCommitTS(ts)
					continue
				}
				rts := c.ReadTS()
				if hw := c.Allocated(); rts > hw {
					return fmt.Errorf("ReadTS %d above the allocated high-water %d", rts, hw)
				}
				if rts < last {
					return fmt.Errorf("the frontier went backwards: %d after %d", rts, last)
				}
				for ts := last + 1; ts <= rts; ts++ {
					if !published[ts].Load() {
						return fmt.Errorf("the frontier %d passed timestamp %d, which is not published", rts, ts)
					}
				}
				last = rts
			}
			return nil
		}
		stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: ops, Levels: []int{level}})
		if rts, hw := c.ReadTS(), c.Allocated(); rts != hw || c.InFlightCommits() != 0 {
			t.Fatalf("level %d: after every publication ReadTS = %d, Allocated = %d, InFlightCommits = %d", level, rts, hw, c.InFlightCommits())
		}
	}
}

// TestClockTxIDs: transaction ids minted concurrently are distinct, above
// TxIDBase, below AbortedTS and increasing per caller; the implicit and bounded
// forms carry their flag and only it.
func TestClockTxIDs(t *testing.T) {
	env := testfw.Begin(t)
	for _, level := range stress.Levels(env) {
		var c mvcc.Clock
		ids := make([][]uint64, level)
		worker := func(_ context.Context, g *stress.Goroutine) error {
			var last uint64
			for range g.Ops {
				var id uint64
				switch g.Rand.IntN(3) {
				case 0:
					id = c.NextTxID()
				case 1:
					id = c.NextImplicitTxID()
					if !mvcc.IsImplicitTx(id) || mvcc.IsBoundedTx(id) {
						return fmt.Errorf("NextImplicitTxID returned %#x: implicit=%t bounded=%t", id, mvcc.IsImplicitTx(id), mvcc.IsBoundedTx(id))
					}
				default:
					id = c.NextBoundedTxID()
					if !mvcc.IsBoundedTx(id) || mvcc.IsImplicitTx(id) {
						return fmt.Errorf("NextBoundedTxID returned %#x: implicit=%t bounded=%t", id, mvcc.IsImplicitTx(id), mvcc.IsBoundedTx(id))
					}
				}
				if id < mvcc.TxIDBase || id == mvcc.AbortedTS {
					return fmt.Errorf("transaction id %#x outside the in-flight range", id)
				}
				seq := id &^ (mvcc.ImplicitTxBit | mvcc.BoundedTxBit)
				if seq <= last {
					return fmt.Errorf("transaction id %#x (flag-free %#x) not above the caller's previous %#x", id, seq, last)
				}
				last = seq
				ids[g.Index] = append(ids[g.Index], seq)
			}
			return nil
		}
		stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(env.Rand(), 3000), Levels: []int{level}})
		all := slices.Concat(ids...)
		slices.Sort(all)
		for i := 1; i < len(all); i++ {
			if all[i] == all[i-1] {
				t.Fatalf("level %d: transaction id %#x minted twice", level, all[i])
			}
		}
	}
}

// horizonModel is the serial model of an mvcc.Horizon: the start of every
// registered reader, the claimed-but-unpublished slots, and the readers that
// found no slot.
type horizonModel struct {
	ts      map[int]uint64 // slot -> published start
	holding map[int]bool   // slots claimed by EnterHolding, not yet published
	unreg   int
}

// oldest is the documented watermark: zero while a reader holds no slot or a
// claimed slot is unpublished; otherwise the minimum of fallback and every
// published start (the fallback is a ceiling, horizon.go).
func (m *horizonModel) oldest(fallback uint64) uint64 {
	if m.unreg > 0 || len(m.holding) > 0 {
		return 0
	}
	o := fallback
	for _, ts := range m.ts {
		o = min(o, ts)
	}
	return o
}

// TestHorizonTruthTable drives an mvcc.Horizon serially with random Enter,
// EnterHolding, Publish and Leave calls, including more readers than
// HorizonCapacity, and checks Oldest, Active and Unregistered against the
// model after every call.
func TestHorizonTruthTable(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var h mvcc.Horizon
	m := &horizonModel{ts: map[int]uint64{}, holding: map[int]bool{}}
	var unregSlots []int
	live := func() []int {
		s := make([]int, 0, len(m.ts)+len(m.holding))
		for k := range m.ts {
			s = append(s, k)
		}
		for k := range m.holding {
			s = append(s, k)
		}
		slices.Sort(s)
		return s
	}
	burst := false
	for step := range testfw.AtLeast(r, 6000) {
		if !burst && step > 1000 && testfw.Rarely(r) {
			burst = true // fill every slot once, so some readers get none
		}
		target := 32
		if burst {
			target = mvcc.HorizonCapacity + 8
		}
		n := len(m.ts) + len(m.holding) + m.unreg
		switch op := r.IntN(10); {
		case op < 5 && n < target:
			ts := uint64(testfw.IntBetween(r, 1, 1000))
			slot := h.Enter(ts)
			if len(m.ts)+len(m.holding) >= mvcc.HorizonCapacity {
				m.unreg++
				unregSlots = append(unregSlots, slot)
				break
			}
			if _, dup := m.ts[slot]; dup || m.holding[slot] {
				t.Fatalf("step %d: Enter returned slot %d, already held", step, slot)
			}
			m.ts[slot] = ts
		case op < 6 && n < target && len(m.ts)+len(m.holding) < mvcc.HorizonCapacity:
			slot := h.EnterHolding()
			m.holding[slot] = true
		case op < 7 && len(m.holding) > 0:
			for slot := range m.holding {
				ts := uint64(testfw.IntBetween(r, 1, 1000))
				h.Publish(slot, ts)
				delete(m.holding, slot)
				m.ts[slot] = ts
				break
			}
		default:
			if m.unreg > 0 && (r.IntN(2) == 0 || len(m.ts)+len(m.holding) == 0) {
				i := r.IntN(len(unregSlots))
				h.Leave(unregSlots[i])
				unregSlots = slices.Delete(unregSlots, i, i+1)
				m.unreg--
				break
			}
			if l := live(); len(l) > 0 {
				slot := l[r.IntN(len(l))]
				h.Leave(slot)
				delete(m.ts, slot)
				delete(m.holding, slot)
			}
			if burst && len(m.ts)+len(m.holding)+m.unreg < 32 {
				burst = false
			}
		}
		fallback := uint64(testfw.IntBetween(r, 1, 1200))
		if got, want := h.Oldest(fallback), m.oldest(fallback); got != want {
			t.Fatalf("step %d: Oldest(%d) = %d, want %d (%d published, %d holding, %d unregistered)",
				step, fallback, got, want, len(m.ts), len(m.holding), m.unreg)
		}
		if got, want := h.Active(), len(m.ts)+len(m.holding); got != want {
			t.Fatalf("step %d: Active() = %d, want %d", step, got, want)
		}
		if got := h.Unregistered(); got != int64(m.unreg) {
			t.Fatalf("step %d: Unregistered() = %d, want %d", step, got, m.unreg)
		}
	}
}

// TestHorizonConcurrent: while a reader is registered, no concurrent Oldest
// returns a watermark above its start; after every reader left, Oldest
// returns the fallback.
func TestHorizonConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	var h mvcc.Horizon
	worker := func(_ context.Context, g *stress.Goroutine) error {
		for range g.Ops {
			ts := uint64(testfw.IntBetween(g.Rand, 1, 1<<20))
			slot := h.Enter(ts)
			for range 3 {
				if o := h.Oldest(1 << 21); o > ts {
					h.Leave(slot)
					return fmt.Errorf("Oldest = %d while a reader that started at %d is registered", o, ts)
				}
			}
			h.Leave(slot)
		}
		return nil
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(env.Rand(), 4000), Levels: stress.Levels(env)})
	if o := h.Oldest(77); o != 77 || h.Active() != 0 {
		t.Fatalf("after every reader left: Oldest(77) = %d, Active = %d", o, h.Active())
	}
}

// TestGateExclusion: weak holders run together, a strong holder runs alone.
func TestGateExclusion(t *testing.T) {
	env := testfw.Begin(t)
	var g mvcc.Gate
	var weak, strong atomic.Int64
	worker := func(ctx context.Context, gr *stress.Goroutine) error {
		for range gr.Ops {
			if gr.Rand.IntN(20) == 0 {
				if !strongLock(ctx, &g) {
					return nil // the level is stopping; the cancelled acquisition holds nothing
				}
				if n := strong.Add(1); n != 1 || weak.Load() != 0 {
					return fmt.Errorf("strong holder with %d strong and %d weak holders", n, weak.Load())
				}
				strong.Add(-1)
				g.StrongUnlock()
				continue
			}
			slot := g.WeakLock(gr.Rand.Uint64())
			weak.Add(1)
			if strong.Load() != 0 {
				return fmt.Errorf("weak holder while %d strong holders hold the gate", strong.Load())
			}
			weak.Add(-1)
			g.WeakUnlock(slot)
		}
		return nil
	}
	stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(env.Rand(), 4000), Levels: stress.Levels(env)})
	if n := g.WeakHolders(); n != 0 {
		t.Fatalf("%d weak holders after every holder released", n)
	}
}

// TestGateWithdrawal: a strong acquisition that times out behind a weak holder
// returns the context's error within its bound and leaves the gate as if it
// had never been requested; a weak acquisition behind a strong holder does the
// same.
func TestGateWithdrawal(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 6) {
		var g mvcc.Gate
		wait := time.Duration(testfw.IntBetween(r, 1, 20)) * time.Millisecond
		slot := g.WeakLock(r.Uint64())
		// start is read before the context is made: its deadline is fixed at
		// creation, so an instant taken after it can be less than wait before
		// the deadline (a measured 8.998958 ms against a 9 ms bound).
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		err := g.StrongLockCtx(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("row %d: StrongLockCtx behind a weak holder = %v, want context.DeadlineExceeded", i, err)
		}
		if el := time.Since(start); el < wait || el > wait+2*time.Second {
			t.Fatalf("row %d: StrongLockCtx gave up after %v, bound %v", i, el, wait)
		}
		s2, ok := g.TryWeakLock(r.Uint64())
		if !ok {
			t.Fatalf("row %d: a withdrawn strong request still excludes weak holders", i)
		}
		g.WeakUnlock(s2)
		g.WeakUnlock(slot)

		g.StrongLock()
		ctx, cancel = context.WithTimeout(context.Background(), wait)
		_, err = g.WeakLockCtx(ctx, r.Uint64())
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("row %d: WeakLockCtx behind a strong holder = %v, want context.DeadlineExceeded", i, err)
		}
		g.StrongUnlock()
		if s3, ok := g.TryWeakLock(r.Uint64()); !ok {
			t.Fatalf("row %d: the gate refuses a weak holder after the strong holder left", i)
		} else {
			g.WeakUnlock(s3)
		}
	}
}

// strongLock takes g's strong lock bounded by ctx and reports whether it holds
// it; a false result holds nothing (mvcc.Gate.StrongLockCtx).
func strongLock(ctx context.Context, g *mvcc.Gate) bool { return g.StrongLockCtx(ctx) == nil }
