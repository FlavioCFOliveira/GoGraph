package undo

import (
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// retention.go — the undo retention budget of the paged engine (sprint 382
// task 3429; undo design §7, ladder step 2), the successor of the current
// engine's graph/lpg/mvcc_retention.go, which stays in force for that engine
// (D16a).
//
// # What changes, what does not
//
// The current engine estimates retained bytes from version-record counts
// weighted by measured Go sizes. The paged engine counts what undo actually
// holds: live undo pages × PageSize ([Store.LiveUndoBytes]), maintained exactly
// by the undo append path and by purge, without the one page each idle stream
// keeps, which holds no history and which no revocation could reclaim (D652,
// space.go). When the live bytes exceed the budget after a purge pass, which has
// purged everything that the horizon it read allows, the OLDEST reader is revoked
// if it opted in to revocation and that pass reached it (its start is not after
// that horizon: [Retention.enforce]). It is revoked through
// mvcc.Horizon.RevokeOldest; it stops holding the horizon, the next pass purges
// the history it alone needed, and its next validation fails with
// mvcc.ErrSnapshotTooOld. A reader that did not opt in (mvcc.Horizon
// MarkRevocable) is never revoked: when it is the oldest, the history behind it
// stays, and [RetentionStats.HeldByPlain] counts each pass that found this.
//
// # The commit-status rings
//
// A reader also keeps the entries of the transactions that ended after it began in the
// commit-status rings (mvcc.CommitStatus), which have a fixed size: writers are refused
// with mvcc.ErrNoUndoStream when no stream has a free entry. Small transactions fill the
// rings long before their undo reaches a byte budget (rmp #3959: 65,536 commits held
// 12 MiB of the 8 GiB budget). So the oldest reader that opted in is revoked as well when
// the rings are nearly full ([Purger.ringsNearlyFull]), by the same rule.
//
// # Relation to the space limit
//
// The budget defaults to the store's UndoSpaceLimit, so revocation is the
// ladder's second step exactly as undo design §7 orders it; a smaller budget
// revokes earlier and keeps the hard limit of space.go (step 3, typed error to
// writers) further away.

// RetentionConfig configures [NewRetention].
//
// A RetentionConfig is a plain value; NewRetention does not retain it.
type RetentionConfig struct {
	// Store is the undo store whose live bytes are bounded.
	Store *Store
	// Horizon holds the readers that may be revoked; Clock supplies the
	// fallback of Horizon.RevokeOldest.
	Horizon *mvcc.Horizon
	Clock   *mvcc.Clock
	// Bytes is the retention budget: positive sets it, 0 selects the
	// store's UndoSpaceLimit, negative disables revocation, also for nearly
	// full commit-status rings.
	Bytes int64
}

// RetentionStats is a point-in-time view of the retention budget. It is a
// plain value.
type RetentionStats struct {
	// Budget is the budget in force (negative when disabled); LiveBytes the
	// live undo bytes it is enforced against ([Store.LiveUndoBytes]: idle
	// streams' pages excluded, D652).
	Budget, LiveBytes int64
	// Revoked counts revocations; HeldByPlain and Suspended count the
	// enforcement attempts that could revoke nobody because the oldest
	// reader is not revocable or the horizon is suspended; Raced those whose
	// victim left during the attempt.
	Revoked, HeldByPlain, Suspended, Raced uint64
}

// Retention enforces the undo retention budget: purge calls it after every pass
// ([PurgeConfig.Retention]) and readers validate against it
// ([Retention.Check]).
//
// Retention is safe for concurrent use by any number of goroutines: the budget
// and counters are atomics, enforcement runs on the single purge goroutine
// (concurrent enforcement would still revoke each reader at most once,
// mvcc.Horizon.RevokeOldest's compare-and-swap), and Check is one atomic load.
type Retention struct {
	s       *Store
	horizon *mvcc.Horizon
	clock   *mvcc.Clock
	budget  atomic.Int64

	revoked, heldByPlain, suspended, raced atomic.Uint64
}

// NewRetention returns the retention budget of cfg.Store.
func NewRetention(cfg *RetentionConfig) (*Retention, error) {
	if cfg == nil || cfg.Store == nil || cfg.Horizon == nil || cfg.Clock == nil {
		return nil, fmt.Errorf("%w: retention needs a store, a horizon and a clock", ErrInvalidConfig)
	}
	r := &Retention{s: cfg.Store, horizon: cfg.Horizon, clock: cfg.Clock}
	r.budget.Store(cfg.Bytes)
	return r, nil
}

// SetBytes sets the retention budget: positive sets it, 0 restores the store's
// UndoSpaceLimit, negative disables revocation (a revocable reader then holds
// history for as long as it is open, like a plain one). A budget the live
// bytes already exceed wakes purge, whose next pass enforces it.
func (r *Retention) SetBytes(n int64) {
	r.budget.Store(n)
	if r.Over() {
		r.s.wakePurge()
	}
}

// Bytes returns the budget in force, or a negative value when revocation is
// disabled.
func (r *Retention) Bytes() int64 {
	if b := r.budget.Load(); b != 0 {
		return b
	}
	return r.s.UndoSpaceLimit()
}

// Over reports whether the live undo bytes exceed an enabled budget.
func (r *Retention) Over() bool {
	b := r.Bytes()
	return b > 0 && r.s.LiveUndoBytes() > b
}

// Check returns mvcc.ErrSnapshotTooOld when the revocable reader registered in
// horizon slot slot has been revoked, and nil otherwise. A nil result proves
// that every read the reader made before the call was exact (the validation
// argument of graph/mvcc/horizon_revoke.go). One atomic load.
func (r *Retention) Check(slot int) error {
	if r.horizon.Revoked(slot) {
		return mvcc.ErrSnapshotTooOld
	}
	return nil
}

// Stats returns a point-in-time view of the budget. It takes no lock.
func (r *Retention) Stats() RetentionStats {
	return RetentionStats{
		Budget:      r.Bytes(),
		LiveBytes:   r.s.LiveUndoBytes(),
		Revoked:     r.revoked.Load(),
		HeldByPlain: r.heldByPlain.Load(),
		Suspended:   r.suspended.Load(),
		Raced:       r.raced.Load(),
	}
}

// enforce revokes the oldest revocable reader when the live undo bytes exceed
// the budget or ringsFull reports that the commit-status rings are nearly full, and
// reports whether purge should pass again at once (a reader
// was revoked or left, so the horizon may have moved).
//
// Purge calls it at the end of a pass that purged all that horizon, the one the
// pass read, allows. Only a reader that began at or before that horizon is
// revoked: all history left was committed after it began, or is the undo of
// transactions that have not ended, which counts for the budget too. Before a younger reader
// there may be history that no reader needs and that the pass did not reach,
// because an older reader has left since, or was about to publish its start (the
// horizon is then 0), or because the reader began during the pass (rmp #4122). The
// next pass reads the horizon again and reaches that reader if it is still the
// oldest: no reader that holds history is spared for longer.
func (r *Retention) enforce(horizon uint64, ringsFull bool) bool {
	if r.Bytes() < 0 || !ringsFull && !r.Over() {
		return false
	}
	res, _ := r.horizon.RevokeOldest(min(r.clock.ReadTS(), horizon+1))
	switch res {
	case mvcc.RevokeDone:
		r.revoked.Add(1)
		metrics.IncCounter("undo.retention.revocations", 1)
		return true
	case mvcc.RevokeRaced:
		r.raced.Add(1)
		return true
	case mvcc.RevokeNotRevocable:
		r.heldByPlain.Add(1)
		metrics.IncCounter("undo.retention.held_by_plain_reader_passes", 1)
	case mvcc.RevokeSuspended:
		r.suspended.Add(1)
		metrics.IncCounter("undo.retention.suspended_passes", 1)
	case mvcc.RevokeNone:
		// No reader that the pass reached holds history back: the excess is
		// in-flight writers' undo, freed when they end, or for the next pass.
	}
	return false
}
