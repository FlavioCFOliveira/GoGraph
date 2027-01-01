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
// its occupancy bit set. The next reader takes it with one compare-and-swap from idle to its own
// value. So the start and the end of a snapshot write the line of that slot and no other, when each
// goroutine comes back to a slot of its own. It does, because the place where it looks first follows from the
// address of its stack ([slotHint]): nothing has to be kept, taken or given back for it.
//
// The place is a hint and never decides anything. THE SLOT DECIDES: whoever wins the
// compare-and-swap from idle has it, and nobody else until it is idle again. A reader that finds the
// slot taken, by a snapshot around its own or by a goroutine with the same place, looks at the next ones
// (hintTries), and then for a free one ([Horizon.register]). Once the free slots are used up it takes any
// idle one ([Horizon.adopt]).
//
// Slots past the first idleSlots are given back as before. So idle slots cost a scan of
// [Horizon.Oldest] at most idleSlots loads, and none that nobody has ever looked at first.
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

import "unsafe"

// slotIdle is the value of a slot that no reader has and whose occupancy bit is still set. It is the
// revocation mark without a timestamp, which no reader's slot can hold: [Horizon.Publish] stores a
// timestamp plus one, and a slot is marked revoked only after that. The scans that pass over
// revoked readers pass over it with the same test.
const slotIdle = slotRevoked

// idleSlots is the number of slots that stay with the workers: those of the inline pages. It is far
// above the processors of a host, and the snapshots of a store that sit open beside them.
const idleSlots = inlinePages * 64

// hintTries is the number of slots that a reader looks at from its place on.
const hintTries = 4

// slotHint returns the place of the calling goroutine among the first idleSlots slots: one that stays the
// same while its stack does, and differs for stacks that lie near each other. It takes no
// load and no atomic operation. A sync.Pool, which knows the processor, cost a single worker as much
// as the words that the idle slots spare it.
func slotHint() int {
	var local byte
	// 2 KiB is the size of the smallest stack; the multiplier is that of Fibonacci hashing.
	addr := uint64(uintptr(unsafe.Pointer(&local))) >> 11 //nolint:gosec // G103: the address is a number to hash; no pointer is made from it
	return int(addr * 0x9E3779B97F4A7C15 >> (64 - 7) & (idleSlots - 1))
}

// take gives a slot to a reader and stores v in it: its timestamp plus one, or holdEverything.
func (h *Horizon) take(v uint64) int {
	no := slotHint()
	for range hintTries {
		sl := &h.inline[no>>6][no&63]
		switch sl.ts.Load() {
		case slotIdle:
			if sl.ts.CompareAndSwap(slotIdle, v) {
				return no
			}
		case 0:
			if h.claimInline(no) {
				sl.ts.Store(v)
				return no
			}
		}
		no = (no + 1) & (idleSlots - 1)
	}
	no, sl := h.register()
	sl.ts.Store(v)
	return no
}

// claimInline claims slot no of the inline pages when nobody ever has.
func (h *Horizon) claimInline(no int) bool {
	w := no >> 6
	// The page BEFORE the bit, as in [Horizon.claim].
	if h.pages[w].Load() == nil {
		h.pages[w].CompareAndSwap(nil, &h.inline[w])
	}
	bit := uint64(1) << uint(no&63)
	return h.occ[w].bits.Or(bit)&bit == 0
}

// leaveIdle ends the hold of a reader on slot, one of the first idleSlots, and reports whether a
// reader had it. The slot alone says so: it is 0 until its first reader has stored a value in it
// ([Horizon.take]), and idle when no reader has it, so the occupancy word is not read.
func (h *Horizon) leaveIdle(slot int) bool {
	sl := &h.inline[slot>>6][slot&63]
	if v := sl.ts.Load(); v == 0 || v == slotIdle {
		return false
	}
	sl.ts.Store(slotIdle)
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
