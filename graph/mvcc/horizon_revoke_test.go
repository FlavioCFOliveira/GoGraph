package mvcc

import (
	"sync"
	"testing"
)

// TestHorizonRevoke_Outcomes pins every outcome of RevokeOldest and what a
// revocation does to the watermark (rmp #3141).
func TestHorizonRevoke_Outcomes(t *testing.T) {
	var h Horizon
	if res, _ := h.RevokeOldest(100); res != RevokeNone {
		t.Fatalf("empty horizon: got %v, want none", res)
	}

	plain := h.Enter(10)
	if res, ts := h.RevokeOldest(100); res != RevokeNotRevocable || ts != 10 {
		t.Fatalf("plain oldest: got %v at %d, want not revocable at 10", res, ts)
	}

	rev := h.Enter(20)
	h.MarkRevocable(rev)
	// The plain reader at 10 is still the oldest: revoking the one at 20 would free
	// nothing, so nothing is revoked.
	if res, _ := h.RevokeOldest(100); res != RevokeNotRevocable || h.Revoked(rev) {
		t.Fatalf("plain reader older than the revocable one: got %v, revoked=%v", res, h.Revoked(rev))
	}
	h.Leave(plain)

	if got := h.Oldest(100); got != 20 {
		t.Fatalf("watermark before revocation = %d, want 20", got)
	}
	if res, ts := h.RevokeOldest(100); res != RevokeDone || ts != 20 {
		t.Fatalf("revocable oldest: got %v at %d, want revoked at 20", res, ts)
	}
	if !h.Revoked(rev) {
		t.Fatal("Revoked reports false for the revoked slot")
	}
	if got := h.Oldest(100); got != 100 {
		t.Fatalf("watermark after revocation = %d, want the fallback 100: a revoked reader must hold nothing back", got)
	}
	if ts, occ := h.SlotState(rev); ts != 20 || !occ {
		t.Fatalf("SlotState of a revoked slot = (%d, %v), want (20, true)", ts, occ)
	}
	// A revoked reader is not revoked twice, and is not the oldest any more.
	if res, _ := h.RevokeOldest(100); res != RevokeNone {
		t.Fatalf("after revocation: got %v, want none", res)
	}
	h.Leave(rev)
	if h.StaleLeaves() != 0 {
		t.Fatalf("StaleLeaves = %d after leaving a revoked slot, want 0", h.StaleLeaves())
	}

	// A reader not older than the fallback holds nothing back and is left alone.
	young := h.Enter(200)
	h.MarkRevocable(young)
	if res, _ := h.RevokeOldest(100); res != RevokeNone || h.Revoked(young) {
		t.Fatalf("reader newer than the fallback: got %v, revoked=%v", res, h.Revoked(young))
	}
	h.Leave(young)
}

// TestHorizonRevoke_TiesNeedAllRevocable checks that readers sharing the oldest
// instant are revoked only when all of them are revocable.
func TestHorizonRevoke_TiesNeedAllRevocable(t *testing.T) {
	var h Horizon
	a, b := h.Enter(5), h.Enter(5)
	h.MarkRevocable(a)
	if res, _ := h.RevokeOldest(50); res != RevokeNotRevocable {
		t.Fatalf("tie with a plain reader: got %v, want not revocable", res)
	}
	h.MarkRevocable(b)
	for i := 0; i < 2; i++ {
		if res, ts := h.RevokeOldest(50); res != RevokeDone || ts != 5 {
			t.Fatalf("tie revocation %d: got %v at %d", i, res, ts)
		}
	}
	if !h.Revoked(a) || !h.Revoked(b) {
		t.Fatal("both tied readers must be revoked, one per call")
	}
	h.Leave(a)
	h.Leave(b)
}

// TestHorizonRevoke_Suspended checks that nothing is revoked while the oldest
// reader is unknown: a reader between its claim and its publish, or a reader that
// found no slot.
func TestHorizonRevoke_Suspended(t *testing.T) {
	var h Horizon
	r := h.Enter(1)
	h.MarkRevocable(r)
	pending := h.EnterHolding()
	if res, _ := h.RevokeOldest(10); res != RevokeSuspended {
		t.Fatalf("slot claimed but unpublished: got %v, want suspended", res)
	}
	h.Publish(pending, 3)
	h.Leave(pending)

	slots := make([]int, 0, HorizonCapacity)
	for i := 0; i < HorizonCapacity; i++ {
		slots = append(slots, h.Enter(2))
	}
	if res, _ := h.RevokeOldest(10); res != RevokeSuspended || h.Revoked(r) {
		t.Fatalf("unregistered reader present: got %v, revoked=%v", res, h.Revoked(r))
	}
	for _, s := range slots {
		h.Leave(s)
	}
	h.Leave(r)
}

// TestHorizonRevoke_MarkIsANoOpWithoutAPublishedSlot checks the defensive cases.
func TestHorizonRevoke_MarkIsANoOpWithoutAPublishedSlot(t *testing.T) {
	var h Horizon
	h.MarkRevocable(unregistered)
	if h.Revoked(unregistered) {
		t.Fatal("an unregistered reader reports revoked")
	}
	s := h.EnterHolding()
	h.MarkRevocable(s) // not yet published: must not set the bit on holdEverything
	if v := h.slotAt(s).ts.Load(); v != holdEverything {
		t.Fatalf("MarkRevocable before Publish changed the slot to %#x", v)
	}
	h.Leave(s)
}

// TestHorizonRevoke_ConcurrentLeaveAndRevoke races revocation against readers
// entering and leaving; run under -race. A revocation must never land on a slot
// whose occupant did not opt in.
func TestHorizonRevoke_ConcurrentLeaveAndRevoke(t *testing.T) {
	var h Horizon
	const readers, rounds = 8, 2000
	var wg sync.WaitGroup
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				s := h.EnterHolding()
				h.Publish(s, uint64(i))
				revocable := (i+r)%2 == 0
				if revocable {
					h.MarkRevocable(s)
				}
				if h.Revoked(s) && !revocable {
					t.Errorf("a plain reader was revoked")
				}
				h.Leave(s)
			}
		}(r)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds*readers; i++ {
			h.RevokeOldest(^uint64(0) >> 2)
		}
	}()
	wg.Wait()
	if h.StaleLeaves() != 0 || h.Active() != 0 {
		t.Fatalf("stale leaves %d, active %d after the race; want 0 and 0", h.StaleLeaves(), h.Active())
	}
}
