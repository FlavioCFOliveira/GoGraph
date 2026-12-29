package mvcc

// horizon_capacity_test.go — rmp #2315: the reclamation horizon's capacity is
// pinned, in both directions, at a stated number.
//
// Layer: short.

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// wantHorizonCapacity is the capacity this test enforces, written as a LITERAL and
// deliberately not as [horizonSlots].
//
// Asserting against the constant would make the test tautological: shrinking
// horizonSlots would shrink the expectation with it and the test would still pass,
// which is exactly the silent regression AC 3 asks to prevent. The number is stated
// here so a change to capacity has to change this file too, and reviewing that change
// means reading why the number is what it is.
//
// If you are raising capacity deliberately, update this constant and the measured
// table in docs/benchmarks/mvcc-horizon-sizing-2026-08-05.md together.
const wantHorizonCapacity = 1024

// TestHorizon_CapacityIsPinned is the cheap half: the compiled capacity is the number
// the design chose.
func TestHorizon_CapacityIsPinned(t *testing.T) {
	if horizonSlots != wantHorizonCapacity {
		t.Fatalf("horizon capacity is %d, want %d. Capacity is a MEASURED decision, not a "+
			"free parameter: see the rationale on horizonSlots and the table in "+
			"docs/benchmarks/mvcc-horizon-sizing-2026-08-05.md.", horizonSlots, wantHorizonCapacity)
	}
	if horizonSlots&(horizonSlots-1) != 0 {
		t.Fatalf("horizon capacity %d is not a power of two, so Enter's mask is wrong", horizonSlots)
	}
}

// TestHorizon_ReadersPastCapacityAreTracked is the behavioural half (rmp #3959): the
// readers past the capacity get slots of their own, hold the watermark at the oldest
// start and no lower, can be revoked, and are gone when they leave. Before, one such
// reader made the watermark zero, which stopped reclamation altogether.
func TestHorizon_ReadersPastCapacityAreTracked(t *testing.T) {
	testfw.Begin(t)
	const readers = wantHorizonCapacity + 200 // four overflow words
	var h Horizon
	slots := make([]int, 0, readers)
	taken := make(map[int]bool, readers)
	for i := range readers {
		s := h.Enter(uint64(10 + i))
		if s < 0 || taken[s] {
			t.Fatalf("reader %d got slot %d, want one of its own", i+1, s)
		}
		if i < wantHorizonCapacity && s >= wantHorizonCapacity {
			t.Fatalf("reader %d got overflow slot %d below the capacity", i+1, s)
		}
		taken[s] = true
		slots = append(slots, s)
	}
	if got, want := h.Oldest(1<<40), uint64(10); got != want {
		t.Fatalf("Oldest = %d, want %d", got, want)
	}
	if h.Active() != readers || h.Unregistered() != 0 {
		t.Fatalf("Active = %d, Unregistered = %d, want %d and 0", h.Active(), h.Unregistered(), readers)
	}

	// The readers of the fixed slots leave: the watermark is that of an overflow slot.
	for _, s := range slots[:wantHorizonCapacity] {
		h.Leave(s)
	}
	first := slots[wantHorizonCapacity]
	start := uint64(10 + wantHorizonCapacity)
	if got := h.Oldest(1 << 40); got != start {
		t.Fatalf("Oldest = %d with overflow readers only, want %d", got, start)
	}
	if ts, held := h.SlotState(first); ts != start || !held {
		t.Fatalf("SlotState = %d, %t, want %d, true", ts, held, start)
	}
	if res, ts := h.RevokeOldest(1 << 40); res != RevokeNotRevocable || ts != start {
		t.Fatalf("RevokeOldest = %v at %d, want not revocable at %d", res, ts, start)
	}
	h.MarkRevocable(first)
	if res, _ := h.RevokeOldest(1 << 40); res != RevokeDone || !h.SnapshotRevoked(Snapshot{StartTS: start}.WithSlot(first)) {
		t.Fatalf("RevokeOldest = %v, revoked %t, want the overflow reader revoked", res, h.Revoked(first))
	}
	if got := h.Oldest(1 << 40); got != start+1 {
		t.Fatalf("Oldest = %d after the revocation, want %d", got, start+1)
	}

	// A claimed slot holds everything back until its start is published.
	fill := make([]int, 0, wantHorizonCapacity)
	for range wantHorizonCapacity {
		fill = append(fill, h.Enter(1<<30))
	}
	late := h.EnterHolding()
	if late < wantHorizonCapacity {
		t.Fatalf("slot %d, want an overflow slot", late)
	}
	if got := h.Oldest(1 << 40); got != 0 {
		t.Fatalf("Oldest = %d with an unpublished reader, want 0", got)
	}
	h.Publish(late, 7)
	if got := h.Oldest(1 << 40); got != 7 {
		t.Fatalf("Oldest = %d, want the start just published, 7", got)
	}
	for _, s := range append(append(fill, late), slots[wantHorizonCapacity:]...) {
		h.Leave(s)
	}
	if got := h.Oldest(777); got != 777 || h.Active() != 0 || h.StaleLeaves() != 0 {
		t.Fatalf("drained: Oldest = %d, Active = %d, StaleLeaves = %d, want 777, 0 and 0", got, h.Active(), h.StaleLeaves())
	}
	h.Leave(first)
	h.Leave(1 << 20) // never handed out
	if got := h.StaleLeaves(); got != 2 {
		t.Fatalf("StaleLeaves = %d after two releases of slots nobody holds, want 2", got)
	}
}

// TestHorizon_OverflowConcurrent: more goroutines than fixed slots register at once.
// Each has a slot of its own for as long as it is registered, and no watermark passes
// a registered reader.
func TestHorizon_OverflowConcurrent(t *testing.T) {
	testfw.Begin(t)
	const readers, rounds = wantHorizonCapacity + 300, 4
	var (
		h     Horizon
		clock atomic.Uint64
		owner [wantHorizonCapacity * 2]atomic.Int64
		wg    sync.WaitGroup
	)
	clock.Store(100)
	for range rounds {
		var in sync.WaitGroup // every reader is registered at once, once a round
		in.Add(readers)
		for id := range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				slot := h.EnterHolding()
				ts := clock.Add(1)
				h.Publish(slot, ts)
				if !owner[slot].CompareAndSwap(0, int64(id)+1) {
					t.Errorf("slot %d has two owners", slot)
				}
				in.Done()
				in.Wait()
				if wm := h.Oldest(clock.Load()); wm > ts {
					t.Errorf("watermark %d passed a reader registered at %d", wm, ts)
				}
				owner[slot].Store(0)
				h.Leave(slot)
			}()
		}
		wg.Wait()
	}
	if h.Active() != 0 || h.StaleLeaves() != 0 {
		t.Errorf("Active = %d, StaleLeaves = %d, want 0 and 0", h.Active(), h.StaleLeaves())
	}
	if n := len(h.overflow()); n != (readers-wantHorizonCapacity+63)/64 {
		t.Errorf("%d overflow words, want as many as the readers need", n)
	}
}
