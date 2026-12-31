package mvcc

// horizon.go — the reclamation watermark (rmp #2282, MVCC P6 foundation).
//
// # What it is
//
// A version superseded at timestamp T is reachable only by a reader whose start
// timestamp is older than T. Once every active reader has started at or after
// T, nothing can reach that version and it may be freed. The oldest start
// timestamp among active readers is therefore the reclamation watermark, and
// both reference implementations are built on exactly this quantity:
// Memgraph's `commit_log_->OldestActive()`, and PostgreSQL's xmin horizon
// computed by `ComputeXidHorizons()` in procarray.c, which scans every active
// session and keeps the oldest.
//
// # Why it is not simply a registry behind a mutex
//
// A shared list of active readers would be written twice per read, and this
// project already measured what a single shared cache line costs a read path:
// rmp #2203 found that a bare sync.RWMutex degrades 17.6× from 1 to 10 cores
// purely because of its one shared reader counter, and that this — not the
// barrier code around it — is what stops reads scaling. Replacing a barrier
// whose contention is the problem with a registry that has the same problem
// would be self-defeating.
//
// So the slots are STRIPED and padded to a cache line each, and a reader
// touches exactly one of them. Two atomic stores per read, on a line it is
// usually alone on.
//
// # Choosing a slot
//
// Go has no stable per-CPU identity (docs/design-reader-indicator.md). A sync.Pool gives a
// worker the slot back that it left last, as a hint ([Horizon.take], horizon_idle.go): then a
// reader writes no word that another reader writes. A reader without such a slot looks for one, from
// a place that a rotating counter chooses. Correctness does not depend on which slot a reader
// takes, only on it taking one exclusively and giving it back.
//
// # What it deliberately does not do
//
// A stalled reader holds the watermark back, and versions accumulate behind it.
// That is not a defect to be engineered away — it is the same contract
// PostgreSQL has with a long-running transaction and VACUUM, and the same one
// Memgraph has. What the module owes is that the cost be OBSERVABLE, which is
// why [Horizon.Active] exists — and, for a reader that opted in, BOUNDED: such a
// reader can be revoked when the versions retained behind it exceed a budget
// (rmp #3141, horizon_revoke.go), after which it no longer holds the watermark.

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

// horizonSlots is the number of striped slots. A power of two so the rotating
// counter can mask rather than divide. Slots are EXCLUSIVE, so this is also the
// number of readers registered without an overflow word (horizon_overflow.go). See
// [Horizon.Enter].
//
// # Why 1024, from measurement (rmp #2315)
//
// It was 64, and 64 was chosen when a slot was held for the duration of ONE
// STATEMENT. rmp #2307 gave an explicit read transaction a snapshot pinned for its
// whole lifetime, so a slot is now held for a whole transaction INCLUDING WHILE IT
// SITS IDLE. The exhaustion cliff was measured at exactly 65 concurrent read
// transactions, and past it reclamation did not slow down — it SUSPENDED, which by
// this file's own account is the one state in which version memory has no bound.
// Since rmp #3959 a reader past the capacity gets a slot in an overflow word.
//
// The number comes from docs/benchmarks/mvcc-horizon-sizing-2026-08-05.md, which
// measures 64/256/1024/4096 in both the near-empty and near-full regimes. Three
// quantities move differently, so no single "bigger is worse" argument holds:
//
//   - [Horizon.Oldest] WAS O(slots) always, and the sizing decision was taken on the
//     belief that it is not on the query path. THAT BELIEF WAS WRONG (rmp #2292):
//     [Graph.EndRead] calls it on every read whenever versions exist, and it cost a
//     read 200 ns — 29% of a measured 13.44% read regression under a writer. It is now
//     O(ACTIVE READERS) via the occupancy summary; see [Horizon.Oldest];
//   - [Horizon.Enter] near-empty — the per-read-transaction cost, and the only one
//     on a hot path — is FLAT, because the rotating start index probes one slot
//     whatever the capacity: 2.135ns at 64 against 2.186ns at 1024, +2.4%;
//   - [Horizon.Enter] near-full is O(slots), and that is the honest price of the
//     capacity: a system running AT capacity pays the probe.
//
// 4096 was rejected on the measurement, not on an argument about cache sizes: it is
// where Oldest turns super-linear (5.3x for 4x slots, against 4.1x below it) and it
// costs 512 KiB per Graph. 256 was rejected because this module's own load-test grid
// goes to 1024 goroutines, so it would leave the cliff reachable in normal operation.
//
// The capacity survives rmp #2292 unchanged: the defect there was the SCAN, not the
// size, and once the scan is O(active readers) the capacity no longer prices it.
//
// The cost is up to 128 KiB per [Horizon], allocated lazily in 8 KiB pages of 64
// slots as concurrency demands them (rmp #3168; see horizon_pages.go): a graph
// read by one goroutine at a time holds one page.
// TestHorizon_CapacityIsPinned pins the capacity so it cannot regress
// silently.
const horizonSlots = 1024

// horizonWords is the number of 64-bit occupancy words that summarise the slots.
const horizonWords = horizonSlots / 64

// HorizonCapacity is the number of readers that can be registered at once in the
// fixed slots, exported so an operator can compare it against a live reader count
// without reading the source. Readers past it are registered too, in overflow slots
// that are allocated when they are needed (rmp #3959): see [Horizon.Enter] and the
// rationale on horizonSlots.
const HorizonCapacity = horizonSlots

// cacheLine is the padding unit. 128 rather than 64 because Apple silicon
// prefetches pairs of lines, so 64-byte padding still lets two slots share a
// prefetch group.
const cacheLine = 128

// horizonSlot is one reader's announced start timestamp, alone on its cache
// line.
//
// A zero value means the slot is free, or claimed by a reader whose timestamp is not
// known yet. A start timestamp of zero would be indistinguishable from that, so
// [Horizon.Enter] stores startTS+1 and [Horizon.Oldest] subtracts it back; the clock
// starts at 1 for its first commit, but a reader may legitimately start at 0 before
// anything has been committed at all. [slotIdle] is a slot that waits for the worker
// that left it.
type horizonSlot struct {
	ts atomic.Uint64
	// no is the number of the slot, for a reader that got it from [Horizon.mine]. The
	// reader that has the slot writes and reads it.
	no int32
	_  [cacheLine - 12]byte
}

// horizonOcc is one 64-slot occupancy word, alone on its cache line.
//
// # Why an occupancy summary exists at all
//
// [Horizon.Oldest] used to scan every slot unconditionally, which is 1024 distinct
// cache lines — 128 KiB — for a graph with one active reader. That was acceptable
// only while the scan was off the query path, and rmp #2292 measured that it is not:
// [Graph.EndRead] calls it on every read once versions exist, at 200 ns a read.
//
// The summary makes the scan proportional to the number of ACTIVE readers instead of
// to the capacity, which is the same shape PostgreSQL uses: `ComputeXidHorizons`
// walks `procArray->pgprocnos`, a dense list of live backends, not the whole
// `MaxBackends` array. PostgreSQL maintains that list under `ProcArrayLock`; a bitmap
// is the lock-free analogue, and the reason it is a bitmap rather than a dense list
// is that a dense list cannot be compacted without a lock.
//
// Padding per word matters as much as padding per slot: 16 words unpadded would share
// one cache line and turn every registration into a coherence miss for every other,
// which is precisely the shared-counter cost the file header rejects.
type horizonOcc struct {
	bits atomic.Uint64
	_    [cacheLine - 8]byte
}

// Horizon tracks the start timestamps of active readers so a reclaimer can
// compute the oldest version any of them can still reach.
//
// The zero value is ready to use. Safe for concurrent use.
type Horizon struct {
	// inline holds the slots of occupancy words 0 and 1, so a graph whose
	// readers never contend — the claim keeps them in those two words
	// ([Horizon.register]) — allocates no page. See horizon_pages.go for why
	// two words and not one.
	inline [inlinePages]horizonPage
	// pages[w] is occupancy word w's page, published on the first claim in
	// that word: &inline[w] for an inline word, a fresh allocation for any
	// other. Every reader of a page goes through this array, inline words
	// included, so no read path branches on whether a word is inline — that
	// branch is unpredictable once the span is wide and measurably slowed
	// concurrent registration (rmp #3168). A page is never freed, and a slot's
	// occupancy bit is set only after its page is published, so every set bit
	// names a slot whose page exists.
	pages [horizonWords]atomic.Pointer[horizonPage]
	// span is how many occupancy words [Horizon.claim] rotates over, a power of
	// two widened on contention ([Horizon.widen]); zero reads as inlinePages.
	span atomic.Uint32
	_    [cacheLine - 4]byte
	// occ marks which slots are occupied, so [Horizon.Oldest] visits only those.
	//
	// THE BIT SAYS WHERE TO LOOK. A slot's ts is meaningful only while its bit is
	// set, which lets the scan skip a free slot without touching its cache line at
	// all. A reader may have the slot of a set bit, or the slot is idle (horizon_idle.go).
	occ [horizonWords]horizonOcc
	// mine keeps idle slots (*horizonSlot) for the workers that left them.
	mine sync.Pool
	_    [cacheLine]byte
	next atomic.Uint64
	_    [cacheLine - 8]byte
	// ext is the list of overflow words, for the readers past the fixed slots
	// (horizon_overflow.go); extMu serialises its growth.
	ext   atomic.Pointer[[]*horizonExt]
	extMu sync.Mutex
	_     [cacheLine - 16]byte
	// staleLeave counts releases of a slot that NO READER HAD.
	//
	// It is the detector for the one corruption this structure cannot survive. A
	// release of a slot nobody held means either a slot was returned twice or a
	// slot number was invented — and the damage is not to the counter, it is that
	// SOME OTHER READER'S slot is the one that gets released next time round: that
	// reader becomes invisible to [Horizon.Oldest], the watermark advances past its
	// start instant, and versions it can still reach are freed underneath it. The
	// symptom is a snapshot silently reading a value from after its own instant,
	// which is an Isolation violation with nothing anywhere reporting it.
	//
	// Zero is the only correct value. See [Horizon.StaleLeaves].
	staleLeave atomic.Int64
	_          [cacheLine - 8]byte
}

// register claims a slot for a reader that has none to take again ([Horizon.take]).
//
// It looks for a free slot in the two inline words first: those slots stay with the
// workers when they are left, and a graph whose readers find room there never allocates a
// page (rmp #3168). The bit-before-timestamp order of [Horizon.claim] holds unchanged.
// Then it looks at a few of the inline slots for an idle one that no worker has come
// back to, and last at the words of the span ([Horizon.claim]).
func (h *Horizon) register() (int, *horizonSlot) {
	start := int(h.next.Add(1) & (idleSlots - 1))
	for i := range inlinePages {
		w := (start + i) & (inlinePages - 1)
		// The page BEFORE the bit, as in [Horizon.claim]: published once per
		// inline word, then one load of a line nothing writes.
		if h.pages[w].Load() == nil {
			h.pages[w].CompareAndSwap(nil, &h.inline[w])
		}
		occ := &h.occ[w].bits
		for cur := occ.Load(); cur != ^uint64(0); cur = occ.Load() {
			b := bits.TrailingZeros64(^cur)
			if occ.CompareAndSwap(cur, cur|1<<uint(b)) {
				return w<<6 + b, &h.inline[w][b]
			}
		}
	}
	if no, sl, ok := h.adopt(start, adoptTries); ok {
		return no, sl
	}
	return h.claim(h.span.Load())
}

// adoptTries is the number of slots that [Horizon.register] looks at for an idle one. With more
// readers open than inline slots nearly all of them are taken, and a look at each would cost every
// such reader 128 loads of lines that others write.
const adoptTries = 8

// claim reserves a slot exclusively and returns it, in an overflow word when every
// fixed slot is taken.
//
// THE BIT IS CLAIMED BEFORE THE TIMESTAMP IS STORED, and that order is load-bearing
// in the only direction that matters. The reverse — stamp the slot, then advertise it
// — would let [Horizon.Oldest] run between the two and compute a watermark that does
// not account for this reader at all, freeing versions it is about to need. Claiming
// first can only make the scan see a slot whose timestamp is not yet stored, which
// reads as zero — [Horizon.Leave] invalidated it — and [Horizon.Oldest] answers zero
// by holding everything back.
//
// It is the general path, over a span of any width. [Horizon.register] tries the
// inline words first and passes the raw span it read as seen.
func (h *Horizon) claim(seen uint32) (int, *horizonSlot) {
	for {
		span := spanOf(seen)
		// Rotate over WORDS rather than over slots: the word's cache line is the
		// unit two registering readers can contend on, so spreading across words
		// is what spreading is for. Within a word the lowest free bit is taken,
		// which costs nothing extra because each slot has its own line regardless.
		start := int(h.next.Add(1) & uint64(span-1))
		for i := 0; i < span; i++ {
			w := (start + i) & (span - 1)
			occ := &h.occ[w].bits
			cur := occ.Load()
			if cur == ^uint64(0) {
				continue // full; try the next word
			}
			// The page BEFORE the bit: a set bit must always name a slot that
			// exists, for [Horizon.Oldest] and the revocation scan.
			p := h.pageIfPresent(w)
			if p == nil {
				p = h.allocPage(w)
			}
			for {
				b := bits.TrailingZeros64(^cur)
				if occ.CompareAndSwap(cur, cur|1<<uint(b)) {
					return w<<6 + b, &p[b]
				}
				// Another reader changed this word between the load and the CAS:
				// two registrations are contending on one line, which is what
				// spreading exists to prevent.
				h.widen(span)
				if cur = occ.Load(); cur == ^uint64(0) {
					break
				}
			}
		}
		if span == horizonWords {
			break
		}
		// Every word in the span is full; the capacity beyond it is still there.
		h.widen(span)
		seen = h.span.Load()
	}
	if no, sl, ok := h.adopt(0, idleSlots); ok { // before memory is taken for more slots
		return no, sl
	}
	return h.claimOverflow()
}

// unregistered is the slot value of a reader that is not registered.
const unregistered = -1

// Enter announces that a reader with the given start timestamp is active and
// returns the slot it occupies, which must be passed to [Horizon.Leave].
//
// It never blocks and never fails.
//
// # Why a slot is never shared
//
// The first version of this let two readers share a slot, keeping the older
// timestamp. It is UNSOUND, and the failure is silent data loss rather than a
// crash: readers A (start 10) and B (start 20) share a slot holding 10; A
// finishes and clears it; the watermark jumps to the clock; a reclaimer frees
// versions superseded at 15 that B can still reach. The slot is exclusive
// precisely so that "occupied" and "some specific reader is still here" are the
// same statement.
//
// When every fixed slot is taken — more concurrent readers than [HorizonCapacity] —
// the reader takes a slot in an overflow word (horizon_overflow.go), so no reader is
// ever left untracked.
//
// # A slot between its claim and its stamp carries NO timestamp
//
// [Horizon.Leave] invalidates the timestamp before it clears the occupancy bit, so a
// slot being re-claimed reads as zero — "claimed, instant not yet known" — until this
// method stores its new occupant's instant. [Horizon.Oldest] answers zero by holding
// everything back, so the window is conservative.
//
// It used to hold the PREVIOUS occupant's instant instead, which is also conservative
// — an older instant holds back more, given the clock is monotonic — but which makes
// the watermark UNDER-REPORT rather than suspend, and an under-reporting watermark
// cannot be told apart from one that has passed a live reader. See [Horizon.Leave] for
// the measurement that decided it and for what the invariant buys.
func (h *Horizon) Enter(startTS uint64) int {
	return h.take(startTS + 1)
}

// holdEverything is the slot value a reader takes BEFORE it knows its own start
// timestamp. It decodes to a start timestamp of zero, which [Horizon.Oldest]
// reports as a watermark of zero — reclaim nothing.
const holdEverything = 1

// EnterHolding claims a slot for a reader that has NOT yet read the clock, and
// returns it for [Horizon.Publish].
//
// # The race it closes
//
// The obvious sequence is: read the clock, then register. A reclaimer landing
// between the two computes its watermark from a clock that has already moved
// past the reader's start timestamp, and frees versions the reader is about to
// need. The window is nanoseconds and the failure is a wrong answer.
//
// Registering FIRST removes it. Between EnterHolding and Publish the slot holds
// back EVERYTHING, so a reclaimer in that window frees nothing at all; once the
// timestamp is published the ordinary rule applies. The cost is that a
// reclaimer racing a starting reader does no work — the right direction, and
// the window is a single clock read wide.
//
// The barrier used to make this unnecessary: a reader under visMu.RLock
// excluded every writer, and only writers reclaimed. Once reads stop taking the
// barrier, neither half of that is true.
func (h *Horizon) EnterHolding() int {
	return h.take(holdEverything)
}

// Publish announces the start timestamp of a reader that claimed its slot with
// [Horizon.EnterHolding]. It is a no-op for a negative slot.
func (h *Horizon) Publish(slot int, startTS uint64) {
	if slot == unregistered {
		return
	}
	h.slotAt(slot).ts.Store(startTS + 1)
}

// Leave releases the slot a reader took from [Horizon.Enter].
//
// Because a slot is exclusive, clearing it cannot release the watermark on
// another reader's behalf.
//
// A slot that may stay with its worker becomes IDLE, with one store (horizon_idle.go).
// For any other it INVALIDATES THE TIMESTAMP and then clears the OCCUPANCY BIT, in that
// order.
//
// It also DETECTS the release of a slot that was not held: such a slot is idle already,
// or its bit is clear. See
// [Horizon.StaleLeaves] for why that particular corruption is the one worth a
// permanent guard.
//
// # Why the timestamp is invalidated rather than left behind
//
// This method used to leave the timestamp behind, so a slot between its claim and
// its [Horizon.Publish] read as its PREVIOUS occupant's instant. That is safe —
// an older instant holds back more than the arriving reader needs — but it makes
// the watermark UNDER-REPORT for that window, and an under-reporting watermark is
// indistinguishable from the one corruption that matters. Measured: with the
// residue in place the watermark was seen to move BACKWARDS 1 734 to 4 165 times
// per 30-second run of a test of concurrent readers and writers, all of
// it benign, which left no way to assert the invariant that a live reader is never
// passed (rmp #2420).
//
// Zeroing it instead makes an occupied slot's timestamp exactly one of two things:
// zero, meaning "claimed, instant not yet known", which [Horizon.Oldest] answers
// by holding EVERYTHING back; or this occupant's own published instant. Never a
// third reader's stale one. The watermark is then monotone, and
// [Horizon.StaleLeaves] and its lpg counterpart become assertable rather than
// merely informative.
//
// The order is load-bearing: the timestamp is invalidated BEFORE the occupancy bit
// is cleared, because until the bit is cleared this slot is still ours. Zeroing
// after would race a re-claimer's Publish and clobber a LIVE reader's instant,
// which is the unsafe direction.
//
// The cost is one store to a cache line this goroutine already owns — it published
// its own instant into that same line when it entered — against the previous
// version's zero stores. What it buys back is that a pass landing in the claim
// window reclaims nothing instead of reclaiming conservatively, which is a window
// one store wide.
func (h *Horizon) Leave(slot int) {
	if slot < 0 {
		h.staleLeave.Add(1) // no reader holds such a slot
		return
	}
	if slot < idleSlots {
		if !h.leaveIdle(slot) {
			h.staleLeave.Add(1)
		}
		return
	}
	occ := h.occupancy(slot)
	if occ == nil {
		h.staleLeave.Add(1)
		return
	}
	// A slot nobody claimed may have no page; its release is stale, and the bit
	// test below reports it.
	if sl := h.slotIfPresent(slot); sl != nil {
		sl.ts.Store(0)
	}
	mask := uint64(1) << uint(slot&63)
	if old := occ.bits.And(^mask); old&mask == 0 {
		h.staleLeave.Add(1)
	}
}

// StaleLeaves reports how many times a slot was released that no reader had: its
// occupancy bit was clear, or it was idle.
//
// It must be ZERO. A non-zero value means a horizon slot was returned twice, or a
// slot number was released by something that never claimed it, and the consequence
// is an Isolation violation rather than a leak: the next release lands on ANOTHER
// reader's bit, that reader stops being counted by [Horizon.Oldest], and the
// reclamation watermark advances past an instant it can still reach.
//
// Exported so the invariant is observable from outside the package — a test or an
// operator can assert it directly instead of inferring it from a torn read.
//
// Safe for concurrent use.
func (h *Horizon) StaleLeaves() int64 { return h.staleLeave.Load() }

// SlotState reports the start instant a slot currently announces and whether it is
// still occupied, for a caller that must verify a reader is still represented in
// the watermark.
//
// The instant is decoded: it is what [Horizon.Oldest] would contribute for this
// slot, so a reader can compare it against its OWN start timestamp. A REVOKED
// slot (see [Horizon.RevokeOldest]) still reports its occupant's instant, although
// [Horizon.Oldest] no longer counts it; [Horizon.Revoked] tells the two apart. A slot claimed
// but not yet published reads as (0, true), which is the hold-everything state.
// A slot that was never handed out, or that its reader has left, reads as (0, false).
//
// Two atomic loads, no locks and no writes. It exists because the invariant "my
// slot still holds MY instant for as long as I am reading" is the one the whole
// reclamation design rests on, and until this accessor existed it could only be
// checked from inside this package.
//
// Safe for concurrent use.
func (h *Horizon) SlotState(slot int) (startTS uint64, occupied bool) {
	if slot < 0 {
		return 0, false
	}
	occ := h.occupancy(slot)
	if occ == nil {
		return 0, false
	}
	occupied = occ.bits.Load()&(uint64(1)<<uint(slot&63)) != 0
	sl := h.slotIfPresent(slot)
	if sl == nil {
		return 0, occupied
	}
	v := sl.ts.Load()
	switch v {
	case 0:
		return 0, occupied
	case slotIdle:
		return 0, false
	}
	return (v &^ slotFlags) - 1, occupied
}

// Oldest returns the reclamation watermark: the oldest start timestamp any
// active reader announced, or fallback when none is active.
//
// It returns ZERO — reclaim nothing — while any reader has claimed its slot and not
// yet published its start timestamp, which is unknown then.
//
// The caller supplies fallback, normally the clock's current value, because
// only the caller knows a timestamp that is newer than every version yet not
// newer than any reader that has begun. Nothing superseded AFTER the returned
// value may be reclaimed.
//
// No locks and no writes, so a reclaimer may call it as often as it likes without
// disturbing readers.
//
// # Cost: O(active readers), not O(capacity)
//
// It reads the [horizonWords] occupancy words and then only the slots whose bit is
// set, so a graph with k readers costs 16+k loads, and one more for each slot that is idle: at
// most as many as readers were open at once, and never more than [idleSlots]. It used
// to touch all 1024 slot cache lines unconditionally, which cost 448 ns and — because
// [Graph.EndRead] calls this on every read once versions exist — put 200 ns on every
// single read under a writer (rmp #2292).
//
// # A slot claimed but not yet stamped
//
// A reader that has taken its bit but not yet stored its timestamp leaves the slot
// reading zero, which is not a timestamp. The only sound response is to hold
// everything back, exactly as [Horizon.EnterHolding] does for the same reason: the
// arriving reader's start timestamp is not yet known, and assuming anything about it
// would be assuming in the unsafe direction. The window is one store wide, and since
// [Horizon.Leave] invalidates the timestamp it is the ONLY state in which an occupied
// slot reads zero — so this branch is what makes the returned watermark either exact
// or "reclaim nothing", never a stale value from a previous occupant. That is what
// makes a watermark that moves backwards a defect.
func (h *Horizon) Oldest(fallback uint64) uint64 {
	// THE FALLBACK IS A CEILING, NOT A DEFAULT, and that is a correctness fix
	// (rmp #2420).
	//
	// This loop used to carry a `found` flag and take the first occupied slot's
	// timestamp UNCONDITIONALLY — `if !found || ts < oldest` — so the fallback was
	// discarded the moment any reader was seen, and the result could come out ABOVE
	// it. That is unsound, and it is the one hole in this structure's protection of
	// a reader that arrives while a scan is in progress:
	//
	//	reclaimer   samples fallback = 100 (the published frontier)
	//	reader X    claims a slot in a word the scan has ALREADY PASSED, then
	//	            publishes startTS = 104 — invisible to this scan
	//	reader Y    is seen, at startTS = 105
	//	reclaimer   returns 105, having thrown 100 away
	//	sweep       frees every version stamped <= 105, including the one stamped
	//	            105 that X must undo to resolve back to 104
	//	reader X    reads the value committed at 105 through a snapshot pinned at
	//	            104 — over-visible by exactly one transaction
	//
	// Claiming the bit before reading the clock ([Horizon.EnterHolding]) protects a
	// reader the scan SEES — it reads zero and the scan suspends. It cannot protect
	// one the scan never looks at, because the word was read before the bit was set.
	// The fallback is what covers that case, and only because the caller sampled it
	// BEFORE this scan: every reader that appears afterwards begins at or after the
	// frontier of that moment, so a watermark capped at the fallback is below every
	// such reader's start instant by construction.
	//
	// Capping is also cheap and self-correcting: a pass whose readers are all newer
	// than its fallback simply frees less, and the next pass samples a newer
	// fallback. Nothing is retained for longer than one pass.
	oldest := fallback
	for w := 0; w < horizonWords; w++ {
		m := h.occ[w].bits.Load()
		if m == 0 {
			continue
		}
		var known bool
		if oldest, known = h.pageIfPresent(w).oldest(m, oldest); !known { // a page: a bit is set in this word
			return 0
		}
	}
	for _, e := range h.overflow() {
		if m := e.occ.bits.Load(); m != 0 {
			var known bool
			if oldest, known = e.page.oldest(m, oldest); !known {
				return 0
			}
		}
	}
	return oldest
}

// oldest returns the lowest start timestamp in the slots of p that m marks as
// occupied, or ceiling when none is below it. known is false when a slot is claimed
// and its reader's start timestamp not yet published.
func (p *horizonPage) oldest(m, ceiling uint64) (oldest uint64, known bool) {
	oldest = ceiling
	for m != 0 {
		b := bits.TrailingZeros64(m)
		m &= m - 1
		v := p[b].ts.Load()
		if v == 0 {
			return 0, false
		}
		if v&slotRevoked != 0 {
			// A REVOKED reader (rmp #3141) no longer holds anything back: it
			// fails its next validation with ErrSnapshotTooOld, so the versions
			// it alone needed are reclaimable. See [Horizon.RevokeOldest].
			// An idle slot has the same mark and no reader (horizon_idle.go).
			continue
		}
		if ts := (v &^ slotFlags) - 1; ts < oldest {
			oldest = ts
		}
	}
	return oldest, true
}

// Unregistered reports how many active readers have no slot. It is always 0: since
// rmp #3959 a reader past [HorizonCapacity] takes an overflow slot, which
// [Horizon.Active] counts.
func (h *Horizon) Unregistered() int64 { return 0 }

// Active reports how many slots currently hold a reader.
//
// It exists so the cost of a stalled reader is observable rather than merely
// suffered: versions accumulate behind the oldest active reader, and a
// deployment needs to be able to see that happening.
//
// It counts the slots that a reader has: an idle slot keeps its occupancy bit and has none.
func (h *Horizon) Active() int {
	n := 0
	for w := 0; w < horizonWords; w++ {
		m := h.occ[w].bits.Load()
		n += bits.OnesCount64(m)
		if w >= inlinePages {
			continue // no slot of this word is ever idle
		}
		for ; m != 0; m &= m - 1 {
			if h.inline[w][bits.TrailingZeros64(m)].ts.Load() == slotIdle {
				n--
			}
		}
	}
	for _, e := range h.overflow() {
		n += bits.OnesCount64(e.occ.bits.Load())
	}
	return n
}
