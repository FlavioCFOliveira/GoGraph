package mvcc

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// sharedWords is what the readers of h have written into the words they share.
func (h *Horizon) sharedWords() (counter uint64, bits [horizonWords]uint64) {
	for w := range bits {
		bits[w] = h.occ[w].bits.Load()
	}
	return h.next.Load(), bits
}

// TestHorizonIdle_WorkerWritesNoSharedWord: a worker that opens and closes snapshots one after the
// other writes the occupancy words and the counter for its first one and never again, also with a
// snapshot open around them, as the statements of a write transaction have.
func TestHorizonIdle_WorkerWritesNoSharedWord(t *testing.T) {
	testfw.Begin(t)
	const rounds = 5000
	for _, nested := range []bool{false, true} {
		var h Horizon
		round := func(ts uint64) {
			slot := h.EnterHolding()
			h.Publish(slot, ts)
			if nested {
				h.Leave(h.Enter(ts))
			}
			h.Leave(slot)
		}
		round(1)
		before, occupied := h.sharedWords()
		for i := range uint64(rounds) {
			round(i + 2)
		}
		after, now := h.sharedWords()
		// A sync.Pool drops one of four slots in a race build, and has a part for each processor
		// that this goroutine moves to.
		allowed := uint64(4 * runtime.GOMAXPROCS(0))
		if poolDrops {
			allowed = rounds
		}
		if after-before > allowed {
			t.Errorf("nested %t: %d of %d snapshots looked for a slot, want at most %d", nested, after-before, rounds, allowed)
		}
		if after == before && now != occupied {
			t.Errorf("nested %t: an occupancy word changed although no reader looked for a slot", nested)
		}
		if h.Active() != 0 || h.StaleLeaves() != 0 || h.Oldest(77) != 77 {
			t.Errorf("nested %t: %d active, %d stale releases, oldest %d at rest", nested, h.Active(), h.StaleLeaves(), h.Oldest(77))
		}
	}
}

// TestHorizonIdle_DroppedSlotsAreNotLost: garbage collections empty the pool. The idle slots stay idle:
// they count as no reader and hold nothing back, and later readers take them before any slot past the
// fixed ones is made.
func TestHorizonIdle_DroppedSlotsAreNotLost(t *testing.T) {
	testfw.Begin(t)
	var h Horizon
	for round := range 3 {
		slots := make([]int, 0, idleSlots)
		for i := range idleSlots {
			slots = append(slots, h.Enter(uint64(10+i)))
		}
		for _, s := range slots {
			h.Leave(s)
		}
		runtime.GC()
		runtime.GC() // the second one drops what the first kept
		if h.Active() != 0 || h.Oldest(5) != 5 {
			t.Fatalf("round %d: %d active snapshots, oldest %d with no reader, want 0 and the fallback 5", round, h.Active(), h.Oldest(5))
		}
		if res, _ := h.RevokeOldest(1 << 40); res != RevokeNone {
			t.Fatalf("round %d: RevokeOldest met %v among idle slots", round, res)
		}
	}
	taken := map[int]bool{}
	for i := range HorizonCapacity {
		s := h.Enter(uint64(100 + i))
		if taken[s] || s >= HorizonCapacity {
			t.Fatalf("reader %d got slot %d, want one of its own below %d", i, s, HorizonCapacity)
		}
		taken[s] = true
	}
	if h.Active() != HorizonCapacity || h.Oldest(1<<40) != 100 {
		t.Fatalf("%d active, oldest %d, want %d and 100", h.Active(), h.Oldest(1<<40), HorizonCapacity)
	}
	for s := range taken {
		h.Leave(s)
	}
	if h.Active() != 0 || h.StaleLeaves() != 0 {
		t.Errorf("%d active, %d stale releases at rest", h.Active(), h.StaleLeaves())
	}
}

// TestHorizonIdle_SlotDecides: two readers hold a hint to the same slot. One gets it, the other finds a
// slot of its own, and the second release of a slot is reported.
func TestHorizonIdle_SlotDecides(t *testing.T) {
	testfw.Begin(t)
	var h Horizon
	first := h.Enter(10)
	h.Leave(first)
	h.mine.Put(h.slotAt(first)) // the hint twice, as after a reader without one has adopted the slot
	a, b := h.Enter(20), h.Enter(30)
	if a == b {
		t.Fatalf("two readers have slot %d", a)
	}
	if got := h.Oldest(99); got != 20 {
		t.Errorf("Oldest = %d, want 20", got)
	}
	h.Leave(a)
	if ts, held := h.SlotState(a); ts != 0 || held || h.Revoked(a) {
		t.Errorf("a slot that its reader has left reads (%d, %t), revoked %t", ts, held, h.Revoked(a))
	}
	h.MarkRevocable(a) // too late: nobody has it
	if got := h.Oldest(99); got != 30 || h.Active() != 1 {
		t.Errorf("Oldest = %d and %d active, want 30 and 1", got, h.Active())
	}
	h.Leave(a)
	if n := h.StaleLeaves(); n != 1 {
		t.Errorf("StaleLeaves = %d after a slot was left twice, want 1", n)
	}
	h.Leave(b)
}

// TestHorizonIdle_NoWatermarkPassesAReader: workers take their slots again while the watermark is
// computed all the time. A reader registers before it reads the clock, and what a scan returns, with a
// fallback sampled before it, never exceeds the start of a reader that is registered when it ends.
func TestHorizonIdle_NoWatermarkPassesAReader(t *testing.T) {
	env := testfw.Begin(t)
	var (
		h     Horizon
		clock atomic.Uint64
		freed atomic.Uint64 // the highest watermark so far: what is below it is gone
		stop  atomic.Bool
		wg    sync.WaitGroup
		scans sync.WaitGroup
	)
	clock.Store(1)
	rounds := testfw.AtLeast(env.Rand(), 3000)
	scans.Go(func() {
		for !stop.Load() {
			fallback := clock.Load()
			if w := h.Oldest(fallback); w > freed.Load() {
				freed.Store(w)
			}
		}
	})
	for range 8 {
		wg.Go(func() {
			for i := range rounds {
				slot := h.EnterHolding()
				ts := clock.Load()
				h.Publish(slot, ts)
				if i%3 == 0 {
					clock.Add(1)
				}
				inner := h.Enter(ts) // never below the outer one
				h.Leave(inner)
				if f := freed.Load(); f > ts {
					t.Errorf("the watermark came to %d while a reader at %d was registered", f, ts)
				}
				h.Leave(slot)
			}
		})
	}
	wg.Wait()
	stop.Store(true)
	scans.Wait()
	if h.Active() != 0 || h.StaleLeaves() != 0 {
		t.Errorf("%d active, %d stale releases at rest", h.Active(), h.StaleLeaves())
	}
}

// BenchmarkHorizonOpenClose is the start and the end of a snapshot, by 1 and by 8 workers.
func BenchmarkHorizonOpenClose(b *testing.B) {
	for _, workers := range []int{1, 8} {
		b.Run("workers="+itoa(workers), func(b *testing.B) {
			var h Horizon
			var wg sync.WaitGroup
			b.ReportAllocs()
			for range workers {
				wg.Go(func() {
					for i := range b.N / workers {
						slot := h.EnterHolding()
						h.Publish(slot, uint64(i))
						h.Leave(slot)
					}
				})
			}
			wg.Wait()
		})
	}
}
