package lpg

import "github.com/FlavioCFOliveira/GoGraph/graph/mvcc"

// topo_commit.go — recording topology commits in publication order (rmp #3167).
//
// [Graph.TopoGeneration] is an EAGER epoch: it moves when a write is applied,
// before the write's transaction publishes. That is the right signal for a
// structure built from the present, and the wrong one for a structure built as
// of a snapshot instant, because a reader can start between the apply and the
// publication. [Graph.TopoCommitTS] is the publication-ordered counterpart: the
// largest commit timestamp of a transaction that changed topology, recorded
// before that commit can become visible. See graph/mvcc/topo_commit.go for the
// ordering contract and its proof.
//
// # Which commits are recorded
//
// A commit is recorded when the eager epoch has moved between the moment its
// transaction began (writeCtx.topoAtStart) and the moment it is about to become
// ready. Every write that changes the snapshot topology — an edge appended or
// removed, a node tombstoned or revived, an edge label set or cleared — bumps
// the epoch from the transaction's own goroutine before the bracket ends, so a
// transaction that changed topology always sees the epoch move. A transaction
// that changed nothing but labels or properties is recorded only if ANOTHER
// transaction bumped the epoch inside its window, which is conservative: an
// extra record costs a cache reuse, never correctness.
//
// A record an untransacted writer adopted through the ambient slot
// ([mvcc.TouchedAmbient]) is recorded unconditionally, because that writer's
// epoch bump is not ordered before this transaction's ready point.

// TopoCommitTS returns the largest commit timestamp of a transaction that
// changed the graph's topology, recorded before that commit became visible, or
// zero when none has been recorded.
//
// A reader holding a snapshot at start instant S that reads it afterwards may
// rely on this: every topology-changing commit at or below S is at or below
// the returned value. So a structure derived from the topology as of S1 is
// also the structure as of S2 whenever the returned value is at most
// min(S1, S2) and the eager epoch ([Graph.TopoGeneration]) has not moved in
// between.
//
// Monotonic. Safe for concurrent use: it is one atomic load.
func (g *Graph[N, W]) TopoCommitTS() uint64 { return g.mvccClock.TopologyCommitTS() }

// TopoCommitTS returns [Graph.TopoCommitTS] of the underlying graph.
func (v *ReadView[N, W]) TopoCommitTS() uint64 { return v.g.TopoCommitTS() }

// changedTopology reports whether w's commit must be recorded as a topology
// commit. See the file comment.
func (g *Graph[N, W]) changedTopology(w *writeCtx) bool {
	return g.topoGeneration.Load() != w.topoAtStart ||
		w.tx.Touched()&mvcc.TouchedAmbient != 0
}

// noteTopologyCommit records ts as a topology commit when w changed topology.
// The caller guarantees ts is not yet ready and not yet published.
func (g *Graph[N, W]) noteTopologyCommit(w *writeCtx, ts uint64) {
	if g.changedTopology(w) {
		g.mvccClock.NoteTopologyCommit(ts)
	}
}

// allocateReadyNoted allocates a commit instant for info, whose transaction is
// w, and returns it with info marked ready, recording it as a topology commit
// first when w changed topology.
//
// A transaction that changed no topology is allocated and made ready in one
// step, exactly as before. One that did is allocated NOT ready, recorded, and
// only then made ready: a ready record may be published by a helper the moment
// its timestamp exists ([mvcc.Clock.AllocateFor]), so recording after a ready
// allocation could let a reader start at an instant that includes the commit
// and still read the old value. The not-ready window is the owner's own next
// two instructions; a publication stuck behind it waits for the owner, as it
// already does for an instant allocated before a WAL fsync.
func (g *Graph[N, W]) allocateReadyNoted(info *mvcc.CommitInfo, w *writeCtx) uint64 {
	if !g.changedTopology(w) {
		return g.mvccClock.AllocateFor(info, true)
	}
	ts := g.mvccClock.AllocateFor(info, false)
	g.mvccClock.NoteTopologyCommit(ts)
	info.MarkReady()
	return ts
}
