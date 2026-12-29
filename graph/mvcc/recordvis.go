package mvcc

// recordvis.go — the stamp side of record visibility in the paged engine
// (sprint 382, rmp #3425, catalogue need N42; storage format v1 §7.2, §15.7;
// undo design §3.1; gap analysis §13.7).
//
// # Responsibility and boundaries
//
// A paged record carries a stamp — a commit timestamp, [FrozenTS], or the
// writer's txid while it is in flight — and the write sequence (cid) of the
// version inside its transaction. This file maps a stamp into the timestamp
// space of [Visible] and [Conflicts] through the [CommitStatus] table, so the
// paged engine and the current engine answer "may I read it?" and "may I
// overwrite it?" with the SAME two predicates (see conflict.go for why two
// definitions are a defect). It owns that mapping and the statement-level own
// write rule (cid); walking undo chains to an older version belongs to
// store/record, and acting on a conflict to the write path.

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"
)

// ErrInvalidStamp reports a record stamp that names a transaction id the
// commit-status table never minted. It can only come from a corrupt page; the
// caller fails stop.
var ErrInvalidStamp = errors.New("mvcc: record stamp names a transaction id that was never minted")

// AllOwnWrites is the [Snapshot.CID] of a reader that sees every write of its
// own transaction (read-your-writes outside a statement's cursor). Write
// sequences start at 1 and stay below it.
const AllOwnWrites = ^uint32(0)

// Snapshot is what a reader of paged records reads at: its snapshot, its own
// transaction and the write sequence it captured (gap analysis §13.7).
//
// Snapshot is a plain value, comparable with ==, and safe for concurrent use.
type Snapshot struct {
	// StartTS is the visible frontier the reader started at ([Clock.ReadTS]).
	StartTS uint64
	// TxID is the reader's transaction id, or 0 when its transaction has not
	// written (it holds no stream and owns no stamp).
	TxID uint64
	// CID is the write sequence the reader captured: its own versions with a
	// cid below CID are visible, later ones are not (Halloween protection).
	// [AllOwnWrites] sees every own version.
	CID uint32
	// slot is the horizon slot of the reader plus one, 0 when the snapshot
	// names no reader ([Snapshot.WithSlot]).
	slot uint32
	// end is set when the reader has ended, nil when the snapshot is bound to none
	// ([Snapshot.WithEnd]).
	end *atomic.Bool
}

// WithEnd returns s bound to a reader that sets end when it ends. From then on nothing
// holds back what the snapshot reads, so a read path refuses it ([Snapshot.Ended]).
func (s Snapshot) WithEnd(end *atomic.Bool) Snapshot {
	s.end = end
	return s
}

// Ended reports whether the reader s is bound to has ended; false for a snapshot bound to
// none. One atomic load.
func (s Snapshot) Ended() bool { return s.end != nil && s.end.Load() }

// WithSlot returns s bound to the reader registered in horizon slot slot, so a
// read path can tell, when a check fails, whether that reader was revoked
// ([Horizon.SnapshotRevoked]). A number that is no slot returns s unbound.
func (s Snapshot) WithSlot(slot int) Snapshot {
	if slot < 0 || slot >= math.MaxUint32 {
		s.slot = 0
		return s
	}
	s.slot = uint32(slot) + 1
	return s
}

// Slot returns the horizon slot of the reader s is bound to ([Snapshot.WithSlot])
// and true, or false when s names no reader.
func (s Snapshot) Slot() (int, bool) {
	if s.slot == 0 {
		return 0, false
	}
	return int(s.slot) - 1, true
}

// StampTS maps the record stamp stamp, read by a reader running as txID, into
// the timestamp space of [Visible] and [Conflicts]:
//
//	commit ts or FrozenTS     itself
//	txID's own txid           txID
//	COMMITTED(ts)             ts
//	absent                    FrozenTS   (committed, visible to every snapshot)
//	ACTIVE, ABORTING          stamp      (another transaction in flight)
//	ABORTED                   AbortedTS
//
// Own stamps are recognised by stream and sequence, ignoring the flag bits. A
// stamp naming a txid never minted returns an error wrapping
// [ErrInvalidStamp].
//
// StampTS is lock-free and allocates nothing except on the corruption path.
func (t *CommitStatus) StampTS(stamp, txID uint64) (uint64, error) {
	if stamp < TxIDBase {
		return stamp, nil
	}
	if txID >= TxIDBase && txID != AbortedTS && txKey(stamp) == txKey(txID) {
		return txID, nil
	}
	switch st, ts := t.Resolve(stamp); st {
	case StatusCommitted:
		return ts, nil
	case StatusAbsent:
		return FrozenTS, nil
	case StatusAborted:
		return AbortedTS, nil
	case StatusActive, StatusAborting:
		return stamp, nil
	}
	return 0, fmt.Errorf("%w: %#x", ErrInvalidStamp, stamp)
}

// SameTx reports whether a and b, both at or above [TxIDBase], name the same
// transaction: equal stream and sequence, whatever their flag bits. The
// commit-ts index ([CommitStatus.TxIDOf]) returns the flag-free form.
func SameTx(a, b uint64) bool { return txKey(a) == txKey(b) }

// Sees reports whether the record version stamped stamp at write sequence cid
// is visible to s: an own version iff cid < s.CID, any other by
// [Visible](StampTS(stamp), s.StartTS, s.TxID).
func (t *CommitStatus) Sees(s Snapshot, stamp uint64, cid uint32) (bool, error) {
	ts, err := t.StampTS(stamp, s.TxID)
	if err != nil {
		return false, err
	}
	return s.SeesTS(ts, cid), nil
}

// SeesTS is [CommitStatus.Sees] for a stamp already mapped by
// [CommitStatus.StampTS].
func (s Snapshot) SeesTS(ts uint64, cid uint32) bool {
	if s.Own(ts) {
		return cid < s.CID
	}
	return Visible(ts, s.StartTS, s.TxID)
}

// Own reports whether ts, a value returned by [CommitStatus.StampTS], denotes
// s's own transaction.
func (s Snapshot) Own(ts uint64) bool {
	return s.TxID >= TxIDBase && s.TxID != AbortedTS && ts == s.TxID
}

// StampConflicts reports whether a transaction reading at s may NOT overwrite
// a record whose newest version is stamped stamp: [Conflicts] applied to
// StampTS(stamp). The write sequence plays no part — a transaction never
// conflicts with itself — exactly as in the current engine.
func (t *CommitStatus) StampConflicts(s Snapshot, stamp uint64) (bool, error) {
	ts, err := t.StampTS(stamp, s.TxID)
	if err != nil {
		return false, err
	}
	return Conflicts(ts, s.StartTS, s.TxID), nil
}
