package mvcc

// horizon_overflow.go — slots for the readers past [HorizonCapacity] (rmp #3959).
//
// # Why
//
// A reader that found no slot was left untracked: its start instant was unknown, so
// the watermark was zero and nothing could be reclaimed until the last such reader
// had left. 1,100 short overlapping snapshots were enough. The entries of the
// commit-status rings then filled up, and every writer was refused, although no
// reader was older than some hundred commits.
//
// # How
//
// Past the fixed slots a reader takes one in an overflow word: 64 more slots with
// their occupancy bits, allocated when every word before it is full. The words are
// published in one immutable list, replaced as a whole when it grows, so a scan
// reads it with one atomic load and takes no lock. A slot number goes on from
// horizonSlots, so the holder of a slot does not see where it lies. Every
// ordering argument of horizon.go holds: a word is in the published list before a
// bit of it can be set, and a reader that takes a slot in a word the scan did not
// see reads the clock after the scan's fallback was sampled, which caps the result.
//
// The words are never freed. There are as many as the largest number of snapshots
// open at once needs, 8 KiB for 64, so the callers' own concurrency bounds them. A
// horizon with at most [HorizonCapacity] readers pays one atomic load for each scan
// and nothing for each registration.

import "math/bits"

// horizonExt is one overflow word: 64 slots and their occupancy.
type horizonExt struct {
	occ  horizonOcc
	page horizonPage
}

// overflow returns the overflow words published so far.
func (h *Horizon) overflow() []*horizonExt {
	if l := h.ext.Load(); l != nil {
		return *l
	}
	return nil
}

// claimOverflow reserves a slot past the fixed ones.
func (h *Horizon) claimOverflow() (int, *horizonSlot) {
	for {
		words := h.overflow()
		for i, e := range words {
			for cur := e.occ.bits.Load(); cur != ^uint64(0); cur = e.occ.bits.Load() {
				b := bits.TrailingZeros64(^cur)
				if e.occ.bits.CompareAndSwap(cur, cur|1<<uint(b)) {
					return horizonSlots + i<<6 + b, &e.page[b]
				}
			}
		}
		h.extMu.Lock()
		if len(h.overflow()) == len(words) { // nobody else has added one
			grown := make([]*horizonExt, len(words)+1)
			copy(grown, words)
			grown[len(words)] = new(horizonExt)
			h.ext.Store(&grown)
		}
		h.extMu.Unlock()
	}
}

// occupancy returns the occupancy word that holds slot's bit, or nil when no such
// slot was ever handed out.
func (h *Horizon) occupancy(slot int) *horizonOcc {
	if slot < horizonSlots {
		return &h.occ[slot>>6]
	}
	if i, words := (slot-horizonSlots)>>6, h.overflow(); i < len(words) {
		return &words[i].occ
	}
	return nil
}

// overflowSlot returns the state of slot, which is at or past horizonSlots, or nil
// when no such slot was ever handed out.
func (h *Horizon) overflowSlot(slot int) *horizonSlot {
	if i, words := (slot-horizonSlots)>>6, h.overflow(); i < len(words) {
		return &words[i].page[slot&63]
	}
	return nil
}
