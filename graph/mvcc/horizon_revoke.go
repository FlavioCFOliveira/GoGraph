package mvcc

// horizon_revoke.go — revocable readers (rmp #3141).
//
// # Why a reader can be revoked at all
//
// A reader holds the reclamation watermark at its start instant for as long as
// it is open, so one reader left open retains every version written after it
// began, without limit. The module bounds that retention with a byte budget: when
// the retained versions exceed it, the OLDEST reader is revoked. A revoked reader
// stops holding the watermark, the versions it alone needed become reclaimable,
// and its next validation fails with [ErrSnapshotTooOld].
//
// # Why revocation is opt-in per reader
//
// Most read accessors return values, not errors, so a reader that does not
// validate could observe newer committed state through them once its versions
// are freed. Only a reader whose owner validates after reading may be revoked;
// it opts in with [Horizon.MarkRevocable]. Every other reader keeps the
// never-revoked contract and, when it is the oldest, keeps retaining versions:
// [Horizon.RevokeOldest] reports that case as [RevokeNotRevocable] so it is
// observable rather than silent.
//
// # Why validation AFTER reading is exact
//
// The revoker marks the slot with one atomic compare-and-swap, and only then can
// a reclaimer free anything the reader needed, because [Horizon.Oldest] skips the
// slot only once the mark is visible. A reader that loads its slot after its reads
// and finds no mark therefore read before any of its versions could be freed:
// every read it made is exact. This is the seqlock argument, applied to one bit.
//
// # Prior art
//
// PostgreSQL's old_snapshot_threshold (848ef42b, removed in PG17 by f691f5b8)
// tested the snapshot's age on every page access against the page LSN, and every
// structure without a trustworthy LSN (hash indexes 2cc41acd, CREATE INDEX
// bf9a60ee, TOAST 3e2f3c2e) returned wrong results instead of the error. Here the
// test is per READER, not per structure read, so no structure can be missed, and
// it runs once per validation rather than once per access.

import (
	"errors"
	"math/bits"
)

// ErrSnapshotTooOld is returned to a revocable reader whose snapshot was revoked
// because the versions retained for it exceeded the graph's retention budget.
//
// It is RETRIABLE: the reader's results are discarded and nothing was written.
// A retry takes a fresh snapshot. Callers should match it with errors.Is.
var ErrSnapshotTooOld = errors.New("mvcc: snapshot too old: the versions retained for this reader exceeded the retention budget")

const (
	// slotRevocable marks a slot whose occupant validates after reading and may
	// therefore be revoked. Bit 62: a slot value is a commit timestamp plus one,
	// below [TxIDBase] and far below 2^62 for the life of any clock.
	slotRevocable uint64 = 1 << 62
	// slotRevoked marks a revoked slot. [Horizon.Oldest] skips it. Alone it is [slotIdle].
	slotRevoked uint64 = 1 << 63
	// slotFlags is both marks, cleared to decode the timestamp.
	slotFlags = slotRevocable | slotRevoked
)

// MarkRevocable makes the reader in slot revocable. Only the slot's owner calls
// it, after [Horizon.Publish] or [Horizon.Enter] and before [Horizon.Leave]. It is
// a no-op for a negative slot, and for a slot that holds no published instant yet.
//
// Safe for concurrent use with every other method.
func (h *Horizon) MarkRevocable(slot int) {
	if slot < 0 {
		return
	}
	sl := h.slotIfPresent(slot)
	if sl == nil {
		return
	}
	s := &sl.ts
	for {
		v := s.Load()
		if v <= holdEverything || v == slotIdle || v&slotRevocable != 0 {
			return
		}
		// Only the owner writes an unmarked slot; the CAS loop is defensive
		// against nothing but a spurious failure.
		if s.CompareAndSwap(v, v|slotRevocable) {
			return
		}
	}
}

// Revoked reports whether the reader in slot has been revoked. One atomic load. A
// slot that no reader has is never revoked.
//
// Safe for concurrent use.
func (h *Horizon) Revoked(slot int) bool {
	if slot < 0 {
		return false
	}
	sl := h.slotIfPresent(slot)
	if sl == nil {
		return false
	}
	v := sl.ts.Load()
	return v&slotRevoked != 0 && v != slotIdle
}

// SnapshotRevoked reports whether the reader s is bound to
// ([Snapshot.WithSlot]) has been revoked: [Horizon.Revoked] of its slot, and
// false for a snapshot bound to no reader. One atomic load.
//
// A read path that finds a version or an undo record inconsistent calls it
// before it treats the inconsistency as corruption: a revoked reader no longer
// holds the horizon, so purge may have freed and reused what it was following,
// and the inconsistency is its snapshot's age, answered with
// [ErrSnapshotTooOld]. The revocation mark is set before purge can free
// anything the reader needed (see the validation argument above), so a reader
// that observed reused memory observes the mark.
//
// Safe for concurrent use.
func (h *Horizon) SnapshotRevoked(s Snapshot) bool {
	slot, ok := s.Slot()
	return ok && h.Revoked(slot)
}

// RevokeResult is the outcome of [Horizon.RevokeOldest].
type RevokeResult uint8

const (
	// RevokeNone means no reader older than the fallback holds anything back.
	RevokeNone RevokeResult = iota
	// RevokeDone means the oldest reader was revoked.
	RevokeDone
	// RevokeNotRevocable means the oldest reader did not opt in to revocation,
	// so it keeps holding the watermark.
	RevokeNotRevocable
	// RevokeSuspended means reclamation is suspended — a reader is between its claim
	// and its publish — so the oldest reader is unknown.
	RevokeSuspended
	// RevokeRaced means the oldest reader left or changed while it was being
	// revoked; the caller may try again.
	RevokeRaced
)

// String returns the result's name.
func (r RevokeResult) String() string {
	switch r {
	case RevokeNone:
		return "none"
	case RevokeDone:
		return "revoked"
	case RevokeNotRevocable:
		return "not revocable"
	case RevokeSuspended:
		return "suspended"
	case RevokeRaced:
		return "raced"
	}
	return "unknown"
}

// RevokeOldest revokes the oldest active reader when it is revocable, and returns
// the outcome with the revoked reader's start instant.
//
// fallback is the caller's clock sample, as for [Horizon.Oldest]: a reader not
// older than it holds nothing back, so revoking it would free nothing.
//
// When several readers share the oldest instant, revoking one of them frees
// nothing unless all of them can be revoked, so a plain reader among them makes
// the result [RevokeNotRevocable]; otherwise one of them is revoked per call.
//
// It never blocks. It is O(active readers), like [Horizon.Oldest]. Callers should
// serialise it — the module calls it from the single vacuum sweeper — but a
// concurrent call is safe: the compare-and-swap revokes each reader once.
func (h *Horizon) RevokeOldest(fallback uint64) (RevokeResult, uint64) {
	sc := revokeScan{fallback: fallback, oldest: fallback}
	for w := 0; w < horizonWords; w++ {
		if m := h.occ[w].bits.Load(); m != 0 && !sc.page(h.pageIfPresent(w), m) { // a page: a bit is set in this word
			return RevokeSuspended, 0
		}
	}
	for _, e := range h.overflow() {
		if m := e.occ.bits.Load(); m != 0 && !sc.page(&e.page, m) {
			return RevokeSuspended, 0
		}
	}
	if sc.oldest >= fallback {
		return RevokeNone, 0
	}
	if sc.plain || sc.victim == nil {
		return RevokeNotRevocable, sc.oldest
	}
	if !sc.victim.ts.CompareAndSwap(sc.victimV, sc.victimV|slotRevoked) {
		return RevokeRaced, 0
	}
	return RevokeDone, sc.oldest
}

// revokeScan is the state of [Horizon.RevokeOldest]'s scan: the oldest start
// timestamp seen, one revocable reader that has it, and whether a plain reader has
// it too.
type revokeScan struct {
	victim           *horizonSlot
	victimV          uint64
	fallback, oldest uint64
	plain            bool
}

// page adds the slots of p that m marks as occupied. It returns false when a slot
// is claimed and its reader's start timestamp not yet published.
func (sc *revokeScan) page(p *horizonPage, m uint64) bool {
	for m != 0 {
		b := bits.TrailingZeros64(m)
		m &= m - 1
		v := p[b].ts.Load()
		if v == 0 || v == holdEverything {
			return false
		}
		if v&slotRevoked != 0 { // or idle
			continue
		}
		ts := (v &^ slotFlags) - 1
		switch {
		case ts < sc.oldest:
			sc.oldest, sc.victim, sc.plain = ts, nil, false
			fallthrough
		case ts == sc.oldest && ts < sc.fallback:
			if v&slotRevocable == 0 {
				sc.plain = true
			} else if sc.victim == nil {
				sc.victim, sc.victimV = &p[b], v
			}
		}
	}
	return true
}
