package mvcc

// horizon_pages.go — the horizon's slots, allocated in pages as concurrency
// demands them (rmp #3168).
//
// # Why
//
// The horizon's 1024 slots are padded to a cache line each, 128 KiB in all,
// and every graph used to allocate all of them in its constructor: a third of
// the fixed cost of an empty graph, paid by every one of the many small graphs
// the openCypher TCK and the shape generators build, for a capacity only a
// heavily concurrent reader population ever touches.
//
// # How
//
// The slots are split into 16 pages of 64, one per occupancy word. Pages 0 and
// 1 are inline in the Horizon; every other page is allocated by the first
// claim in its word. A reader looks in the inline words first ([Horizon.register]), and
// keeps the slot it finds there for its next snapshot (horizon_idle.go), so readers seldom meet
// on an occupancy word. Only when both are full does [Horizon.claim] rotate over the first
// `span` words. The span starts at the two inline words and doubles, up to all 16, whenever
// a claim finds every word in the span full, or observes contention: its compare-and-swap
// on an occupancy word lost to another reader's. A graph with at most 128 snapshots open at once
// therefore allocates no page. Readers past [HorizonCapacity] go to horizon_overflow.go.
//
// # Why two inline words and not one
//
// Measured on the single-reader register/release (BenchmarkHorizonReal64
// enter-leave/near-empty, Apple M4): the fixed array, which rotated over 16
// words, cost 4.3 ns; the same code pinned to ONE word cost 5.2 ns, and
// rotating over TWO words 4.4 ns. Back-to-back claims and releases on one
// occupancy word serialise on that word's read-modify-writes; alternating
// between two words breaks the chain. One inline page saves 8 KiB per graph
// and costs that 1 ns on every snapshot read; two keep the read at parity.
//
// # What does not change
//
// Exclusivity, the occupancy summary and every ordering
// argument in horizon.go hold as before. The one new ordering is that a page is
// published before any bit in its word can be set, so a reader of a set bit
// always finds the slot's page: both are sequentially consistent atomics, and
// the claim stores the page pointer before its compare-and-swap sets the bit.

// horizonPage is the 64 slots one occupancy word describes.
type horizonPage [64]horizonSlot

// inlinePages is how many occupancy words have their page inline in the
// Horizon. A power of two, so a claim can rotate over them with a mask.
const inlinePages = 2

// allocPage publishes and returns the page for occupancy word w when no claim
// has yet: the inline page for an inline word, a fresh allocation otherwise. Two racing allocators agree on the first page
// published; the loser's is garbage. Kept out of line so the claim's load of
// an existing page ([Horizon.pageIfPresent]) inlines.
func (h *Horizon) allocPage(w int) *horizonPage {
	var fresh *horizonPage
	if w < inlinePages {
		fresh = &h.inline[w]
	} else {
		fresh = new(horizonPage)
	}
	if h.pages[w].CompareAndSwap(nil, fresh) {
		return fresh
	}
	return h.pages[w].Load()
}

// pageIfPresent returns the page for occupancy word w, or nil when it was never
// published, which means no slot in it was ever claimed.
func (h *Horizon) pageIfPresent(w int) *horizonPage {
	return h.pages[w].Load()
}

// slotAt returns slot's state. The caller holds the slot, or read its
// occupancy bit as set, so its page exists.
func (h *Horizon) slotAt(slot int) *horizonSlot { return h.slotIfPresent(slot) }

// slotIfPresent is [Horizon.slotAt] for a slot number the caller does not
// hold: it returns nil when the slot's page was never allocated, which means
// the slot was never claimed and so reads as free. A slot of the inline pages takes no load, and
// this much is inlined into the tests that every read makes.
func (h *Horizon) slotIfPresent(slot int) *horizonSlot {
	if slot < idleSlots {
		return &h.inline[slot>>6][slot&63]
	}
	return h.pagedSlot(slot)
}

// pagedSlot is [Horizon.slotIfPresent] for a slot at or past idleSlots.
func (h *Horizon) pagedSlot(slot int) *horizonSlot {
	if slot >= horizonSlots {
		return h.overflowSlot(slot)
	}
	p := h.pageIfPresent(slot >> 6)
	if p == nil {
		return nil
	}
	return &p[slot&63]
}

// spanOf returns how many occupancy words a claim rotates over, given the raw
// value of [Horizon.span]: zero reads as the inline words.
func spanOf(raw uint32) int {
	if raw != 0 {
		return int(raw)
	}
	return inlinePages
}

// widen doubles the span from seen, up to every word. A claim that read a span
// and then observed contention or a full span calls it; a concurrent widening
// from the same value is the same widening, so only one of them takes effect.
func (h *Horizon) widen(seen int) {
	if seen >= horizonWords {
		return
	}
	raw := h.span.Load()
	cur := raw
	if cur == 0 {
		cur = inlinePages
	}
	if int(cur) != seen {
		return // already widened past what this claim saw
	}
	// From the value read, so the span never moves backwards.
	h.span.CompareAndSwap(raw, uint32(seen*2))
}
