package lpg

// mvcc_retention.go — the retention budget for MVCC versions (rmp #3141).
//
// # The defect it bounds
//
// A reader holds the reclamation watermark at its start instant, so a reader
// left open retains every version written after it began. Measured before this
// file existed: 90 to 270 bytes per write, linear in the reader's age, with no
// ceiling, in every store.
//
// # The bound
//
// A byte budget on the retained versions. When the vacuum has swept everything
// the watermark allows and the retained bytes still exceed the budget, it revokes
// the OLDEST reader that opted in to revocation. The revoked reader stops holding
// the watermark, the next pass frees what it alone was holding, and its next
// validation fails with [ErrSnapshotTooOld]. Readers within the budget keep full
// snapshot isolation.
//
// # What the budget counts: an estimate, from the counters
//
// Each store already keeps an atomic count of its live version records. The
// retained bytes are those counts weighted by a measured per-record size, so the
// write path pays nothing it did not already pay and the estimate needs no scan.
// The sizes are the measured cost of one retained record (rmp #3141 comments
// 1732 and 1736), rounded up. A property version whose OLD value is large — a
// long string, a list — costs more than its estimate: the estimate counts records,
// not payloads.
//
// # What the budget cannot bound
//
//   - A PLAIN reader — [Graph.BeginRead], a write bracket, a checkpoint capture —
//     is never revoked. When it is the oldest reader, the versions behind it stay
//     until it ends; [MVCCStats.RetentionHeldByPlainReader] counts each pass that
//     found this.
//   - When more readers are active than [mvcc.HorizonCapacity], reclamation is
//     suspended and the oldest reader is unknown, so none can be revoked;
//     [MVCCStats.RetentionSuspended] counts each pass that found this.
//   - The versions of a write transaction still in flight belong to no reader
//     and are freed only when it ends.
//
// # Prior art
//
// InnoDB keeps its history-list length as an incremental atomic counter
// (rseg_history_len, mysql-8.4.3 storage/innobase/trx/trx0purge.cc) and bounds it
// by delaying writers; PostgreSQL's old_snapshot_threshold bounded snapshot age
// and was removed in PG17 (f691f5b8). This bound is on memory and acts on the
// reader, not on the writers.

import (
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrSnapshotTooOld is returned to a revocable reader or write transaction whose
// snapshot was revoked because the retained versions exceeded the graph's
// retention budget. It is retriable with a fresh snapshot. It is
// [mvcc.ErrSnapshotTooOld]; match it with errors.Is.
var ErrSnapshotTooOld = mvcc.ErrSnapshotTooOld

// DefaultMVCCRetentionBudget is the retention budget of a new graph: 256 MiB of
// estimated retained versions, about one to two and a half million writes behind
// the oldest revocable reader at the measured 100 to 264 bytes per record.
const DefaultMVCCRetentionBudget int64 = 256 << 20

// The measured bytes one retained version record costs, per store, rounded up
// (rmp #3141 comments 1732 and 1736). They weight the record counts in
// [Graph.RetainedVersionBytes].
const (
	// retainedBytesLabel: 87.2 B measured on distinct nodes, 63.3 B on one node.
	retainedBytesLabel = 88
	// retainedBytesProp: 119.2 B measured on distinct nodes with an int64 value.
	retainedBytesProp = 120
	// retainedBytesAdj: 261.8 B measured on one hub, 102.4 B across sources.
	retainedBytesAdj = 264
	// retainedBytesEdgeSide: 142.1 B measured; rounded up with margin because the
	// edge-side measurement carried an unexplained artefact (comment 1736).
	retainedBytesEdgeSide = 160
	// retainedBytesNodeLife: 100.7 B measured.
	retainedBytesNodeLife = 104
	// retainedBytesIdxPending: one deferred label-index removal, not measured
	// separately; a small fixed record.
	retainedBytesIdxPending = 64
)

// retentionState is the retention budget and its enforcement counters.
type retentionState struct {
	// budget is the configured budget: zero means [DefaultMVCCRetentionBudget],
	// a negative value disables enforcement.
	budget atomic.Int64
	// revoked counts revocations; heldByPlain and suspended count the
	// enforcement attempts that could revoke nobody, by cause.
	revoked     atomic.Int64
	heldByPlain atomic.Int64
	suspended   atomic.Int64
}

// retainedBytesOf weights per-store record counts by their measured sizes.
func retainedBytesOf(labels, props, adj, edgeSide, life, idxPending int64) int64 {
	return labels*retainedBytesLabel + props*retainedBytesProp + adj*retainedBytesAdj +
		edgeSide*retainedBytesEdgeSide + life*retainedBytesNodeLife + idxPending*retainedBytesIdxPending
}

// RetainedVersionBytes returns the ESTIMATED memory held by live version records:
// each store's record count weighted by its measured per-record size. It is the
// quantity the retention budget is enforced against.
//
// No locks and no scan: it sums the stores' existing atomic counters.
//
// Safe for concurrent use.
func (g *Graph[N, W]) RetainedVersionBytes() int64 {
	return retainedBytesOf(g.labelDeltaActive.Load(), g.propDeltaActive.Load(),
		g.adj.VersionCount(), g.EdgeSideVersionCount(), g.nodeLifeActive.Load(),
		g.idxPendingActive.Load())
}

// SetMVCCRetentionBudget sets the retention budget: the estimated bytes of
// retained versions ([Graph.RetainedVersionBytes]) above which the vacuum revokes
// the oldest revocable reader. A positive value sets the budget, zero restores
// [DefaultMVCCRetentionBudget], and a negative value disables enforcement, which
// forfeits the bound: a revocable reader then retains versions for as long as it
// is open, like a plain one.
//
// The change takes effect at the vacuum's next pass.
//
// Safe for concurrent use.
func (g *Graph[N, W]) SetMVCCRetentionBudget(bytes int64) {
	g.ret.budget.Store(bytes)
	if bytes > 0 {
		g.signalRetentionBudget()
	}
}

// MVCCRetentionBudget returns the retention budget in force, in bytes, or a
// negative value when enforcement is disabled.
//
// Safe for concurrent use.
func (g *Graph[N, W]) MVCCRetentionBudget() int64 {
	if b := g.ret.budget.Load(); b != 0 {
		return b
	}
	return DefaultMVCCRetentionBudget
}

// overRetentionBudget reports whether the retained bytes exceed an enabled budget.
func (g *Graph[N, W]) overRetentionBudget() bool {
	b := g.MVCCRetentionBudget()
	return b > 0 && g.RetainedVersionBytes() > b
}

// signalRetentionBudget wakes the vacuum with the budget signal when the retained
// bytes exceed the budget. It never blocks; a pending signal makes it one
// channel-length test.
func (g *Graph[N, W]) signalRetentionBudget() {
	if !g.mvccArmed || len(g.vac.budget) != 0 || !g.overRetentionBudget() {
		return
	}
	select {
	case g.vac.budget <- struct{}{}:
	default:
	}
	g.wakeVacuum()
}

// enforceRetentionBudget revokes the oldest revocable reader when the retained
// bytes exceed the budget, and reports whether the vacuum should pass again at
// once. It is called by the vacuum after a complete sweep, so every version the
// current watermark allows has already been freed.
//
// Called only from the single sweeper, so revocations are serialised.
func (g *Graph[N, W]) enforceRetentionBudget() bool {
	if !g.overRetentionBudget() {
		return false
	}
	res, _ := g.horizon.RevokeOldest(g.mvccClock.ReadTS())
	switch res {
	case mvcc.RevokeDone:
		g.ret.revoked.Add(1)
		metrics.IncCounter("lpg.mvcc.retention.revocations", 1)
		return true
	case mvcc.RevokeRaced:
		// The oldest reader left while it was being revoked, which advanced the
		// watermark on its own: pass again.
		return true
	case mvcc.RevokeNotRevocable:
		g.ret.heldByPlain.Add(1)
		metrics.IncCounter("lpg.mvcc.retention.held_by_plain_reader_passes", 1)
	case mvcc.RevokeSuspended:
		g.ret.suspended.Add(1)
		metrics.IncCounter("lpg.mvcc.retention.suspended_passes", 1)
	case mvcc.RevokeNone:
		// Nothing older than the clock holds anything back: the excess is in-flight
		// writes or churn the next pass frees, and no reader is to blame.
	}
	return false
}

// BeginReadRevocable is [Graph.BeginRead] for a reader that accepts revocation:
// when the retained versions exceed the retention budget
// ([Graph.SetMVCCRetentionBudget]) and this reader is the oldest, the vacuum
// revokes it, and versions it needed may then be freed.
//
// # The caller MUST validate after reading
//
// Reads through a revoked snapshot are not exact: an accessor may return state
// committed after the snapshot's instant. Call [Graph.CheckSnapshot] AFTER the
// reads whose results are used; a nil result proves every read made before the
// call was exact, and [ErrSnapshotTooOld] means the results must be discarded.
// A reader that cannot validate must use [Graph.BeginRead], which is never
// revoked.
//
// The result is released with [Graph.EndRead]. It returns nil when versioning is
// disarmed, exactly as BeginRead does.
//
// Safe for concurrent use.
func (g *Graph[N, W]) BeginReadRevocable() *Snapshot {
	s := g.BeginRead()
	g.MarkRevocable(s)
	return s
}

// MarkRevocable opts the snapshot s, taken with [Graph.BeginRead] or a
// [Session]'s BeginReadCtx, in to revocation, with the obligations
// [Graph.BeginReadRevocable] states. It must be called by the snapshot's owner
// before the snapshot is shared with another goroutine.
//
// A nil snapshot is a no-op, and so is one that found no horizon slot: such a
// reader suspends reclamation altogether and cannot be revoked individually.
// On a graph with a storage backend it routes to the backend's revocation
// ([BackendRevocation]); a backend without that capability never revokes.
func (g *Graph[N, W]) MarkRevocable(s *Snapshot) {
	if s == nil {
		return
	}
	s.revocable = true
	if g.backend != nil {
		if br, ok := g.backend.(BackendRevocation); ok {
			br.MarkRevocable(s)
		}
		return
	}
	g.horizon.MarkRevocable(s.slot)
}

// CheckSnapshot returns [ErrSnapshotTooOld] when the revocable snapshot s has
// been revoked, and nil otherwise. A nil result proves that every read made
// through s BEFORE the call was exact. A snapshot that is not revocable, or nil,
// always yields nil.
//
// On a graph with a storage backend it routes to the backend's revocation
// ([BackendRevocation]).
//
// One atomic load. Safe for concurrent use.
func (g *Graph[N, W]) CheckSnapshot(s *Snapshot) error {
	if s == nil || !s.revocable {
		return nil
	}
	if g.backend != nil {
		if br, ok := g.backend.(BackendRevocation); ok {
			return br.CheckSnapshot(s)
		}
		return nil
	}
	if !g.horizon.Revoked(s.slot) {
		return nil
	}
	return ErrSnapshotTooOld
}

// MarkTxRevocable opts the write transaction tx, opened with
// [Graph.BeginVersionedTx] or a [Session]'s BeginVersionedTxCtx, in to
// revocation. Once its snapshot is revoked, [WriteTx.Err] reports
// [ErrSnapshotTooOld], its further writes are refused, and its end aborts it
// rather than committing. It must be called by the transaction's owner before
// the transaction is shared or written through.
//
// A zero tx, or one on a disarmed graph, is a no-op.
func (g *Graph[N, W]) MarkTxRevocable(tx WriteTx) {
	w := tx.w
	if w == nil || !g.mvccArmed {
		return
	}
	w.snap.revocable = true
	w.revoker = g.horizon
	g.horizon.MarkRevocable(w.snap.slot)
}
