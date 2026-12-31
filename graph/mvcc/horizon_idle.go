package mvcc

// horizon_idle.go — a worker takes again the slot it had last (rmp #4220).
//
// # Why
//
// To give a slot back and to find a free one writes words that every reader writes: the rotating
// counter, and an occupancy word at both ends of the snapshot. Purge needs none of it, only
// the start timestamp in the slot. Opening and closing snapshots became slower with more
// workers: 29.6 million a second with one, 18.3 million with eight.
//
// # How
//
// A reader that leaves one of the first [idleSlots] slots marks it IDLE ([slotIdle]) and keeps
// its occupancy bit set. The slot goes to a sync.Pool, whose part for each processor gives a worker
// the slot back that it left last. The next reader takes it with one compare-and-swap from idle
// to its own value. So the start and the end of a snapshot write the line of that slot and no
// other.
//
// The pool is a hint and never decides anything. THE SLOT DECIDES: whoever wins the
// compare-and-swap from idle has it, and nobody else until it is idle again. A pool may drop a slot
// at a garbage collection, or give one that somebody else has taken: such a reader looks for
// another. No slot is lost with the pool: once the free slots are used up, a reader takes any
// idle one ([Horizon.adopt]).
//
// Slots past the first idleSlots are given back as before. So idle slots cost a scan of
// [Horizon.Oldest] at most idleSlots loads, and none that nobody has ever needed at once.
//
// # Why no reader is missed
//
// [Horizon.Oldest] reads the slot of each set bit and passes over an idle one. It can read "idle" in the
// slot of a reader that is just arriving. That reader's compare-and-swap then comes after the load
// of the scan, and it reads the clock after the compare-and-swap ([Horizon.EnterHolding]).
// So it starts at or after the frontier that the caller of Oldest sampled before the scan, and the
// result is never above that: the same argument as for a reader in a word that the scan has passed.
// A slot that is taken and has no timestamp yet holds everything back, as a slot just claimed does.
//
// A reader that leaves stores idle over its timestamp as its last act. No one else writes the
// slot between its taking and that store, except [Horizon.RevokeOldest], whose compare-and-swap
// names the value it read: it fails on an idle slot, and an idle slot is never its victim.

// slotIdle is the value of a slot that no reader has and whose occupancy bit is still set. It is the
// revocation mark without a timestamp, which no reader's slot can hold: [Horizon.Publish] stores a
// timestamp plus one, and a slot is marked revoked only after that. The scans that pass over
// revoked readers pass over it with the same test.
const slotIdle = slotRevoked

// idleSlots is the number of slots that stay with the workers: those of the inline pages. It is far
// above the processors of a host, and the snapshots of a store that sit open beside them.
const idleSlots = inlinePages * 64

// take gives a slot to a reader and stores v in it: its timestamp plus one, or holdEverything.
func (h *Horizon) take(v uint64) int {
	if sl, ok := h.mine.Get().(*horizonSlot); ok && sl.ts.CompareAndSwap(slotIdle, v) {
		return int(sl.no)
	}
	no, sl := h.register()
	// Exclusive to this reader, and stored before v: whoever takes the slot later from idle reads it
	// after the store of idle that follows v.
	sl.no = int32(no) //nolint:gosec // G115: a slot number is bounded by the readers open at once
	sl.ts.Store(v)
	return no
}

// leaveIdle ends the hold of a reader on slot, one of the first idleSlots, and reports whether a
// reader had it.
func (h *Horizon) leaveIdle(slot int) bool {
	if h.occ[slot>>6].bits.Load()&(1<<uint(slot&63)) == 0 {
		return false // never claimed; a claimed one keeps its bit
	}
	sl := h.slotAt(slot)
	if sl.ts.Load() == slotIdle {
		return false
	}
	sl.ts.Store(slotIdle)
	h.mine.Put(sl)
	return true
}

// adopt takes an idle slot whoever had it, looking at n slots from start on. The slot has no
// timestamp yet.
func (h *Horizon) adopt(start, n int) (int, *horizonSlot, bool) {
	for i := range n {
		no := (start + i) & (idleSlots - 1)
		p := h.pageIfPresent(no >> 6)
		if p == nil {
			continue
		}
		if sl := &p[no&63]; sl.ts.Load() == slotIdle && sl.ts.CompareAndSwap(slotIdle, 0) {
			return no, sl, true
		}
	}
	return unregistered, nil, false
}
