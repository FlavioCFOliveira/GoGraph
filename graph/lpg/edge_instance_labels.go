package lpg

// edge_instance_labels.go — per-CREATE-instance edge label storage.
//
// Sidecar to the per-pair edge_labels.go store so each Cypher CREATE
// call can carry its own label set independent of the merged union the
// adjacency layer maintains. The instance index is the value returned
// by [Graph.IncEdgeCreateCount] for the (src, dst) pair at the time
// CreateRelationship runs, which is 1-based and monotonically
// increasing across CREATE calls targeting the same endpoint pair.
//
// Read path:
//   - [Graph.EdgeLabels] keeps returning the per-pair union, preserving
//     the historical semantics every read in the codebase relies on.
//   - [Graph.EdgeLabelsAt] returns just the labels recorded at a
//     specific instance index, used by Cypher Expand to filter
//     parallel edges by their CREATE-time label rather than the
//     merged union (closes Match2 [6] / Match7 [29] regressions on
//     parallel edges).
//
// Write path:
//   - [Graph.SetEdgeLabelAt] stores per-instance. The existing
//     [Graph.SetEdgeLabel] keeps updating the union store.
//   - CreateRelationship calls both: SetEdgeLabel for the union and
//     SetEdgeLabelAt for the just-incremented instance.

import (
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// edgeInstanceLabelShard holds the per-(src, dst, idx) label sets. Both levels
// below the shard are compact tiered unions stored by value: the per-pair
// instance map is an [instMap] (sprint 339, #2401), so a pair carrying one
// relationship pays one small slice instead of a whole Go map, and the
// innermost per-instance set is a [labelBag] (sprint 221, #1633), so a
// 1-2-label instance pays a small slice too.
type edgeInstanceLabelShard struct {
	m map[edgeKey]instMap[int64, labelBag]
	// v indexes the pre-image chains of the instances a writer has touched, so
	// a reader can reconstruct one instance's type set as of its own start
	// timestamp (rmp #2291).
	v sideVersions[edgeInstanceKey, labelBag]
	// mu guards m. Writers (SetEdgeLabelAt, RemoveEdgeInstance) take the
	// write lock; EdgeLabelsAt reads under a read lock so concurrent
	// per-instance label reads on a shard proceed in parallel.
	mu sync.RWMutex
}

// SetEdgeLabelAt attaches `name` to the directed edge instance
// (src, dst) at the supplied 1-based CREATE index. No-op when either
// endpoint is unknown to the underlying mapper.
//
// SetEdgeLabelAt is safe for concurrent use.//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgeLabelAt used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-ordinal types. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrBackendUnsupported] and changes nothing: the store has no CREATE
// ordinals (D565).
func (g *Graph[N, W]) SetEdgeLabelAt(src, dst N, idx int64, name string) error {
	if g.bdata != nil {
		return unsupportedAt("SetEdgeLabelAt")
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error { return g.setEdgeLabelAtInfo(src, dst, idx, name, tx) })
}

// setEdgeLabelAtInfo is [Graph.SetEdgeLabelAt] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) setEdgeLabelAtInfo(src, dst N, idx int64, name string, tx *writeCtx) error {
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	if idx <= 0 {
		return nil
	}
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return nil
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return nil
	}
	lid := g.reg.intern(name)
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeInstanceLabelShardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.m == nil {
		sh.m = make(map[edgeKey]instMap[int64, labelBag])
	}
	// Both the instMap and the labelBag inside it are stored BY VALUE: mutate
	// local copies and write both back under the shard lock. Each write-back is
	// load-bearing — add may grow or promote the bag, and set may grow or
	// promote the instMap.
	// EVERY write tests the record's head before the presence guard: a peer's
	// uncommitted add makes the type look present (rmp #2947; for every
	// transaction since ACID audit round 6, finding C1).
	if tx != nil {
		if head := sh.v.headStamp(edgeInstanceKey{pair: k, idx: idx}); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreEdgeTypesOrd, head)
			return nil
		}
	}
	im := sh.m[k]
	bag, _ := im.get(idx)
	if bag.has(lid) {
		return nil
	}
	if !g.pushInstanceLabelVersion(sh, k, idx, tx) {
		return nil
	}
	bag.add(lid)
	im.set(idx, bag)
	sh.m[k] = im
	return nil
}

// EdgeLabelsAt returns the labels recorded at instance `idx` of the
// directed edge (src, dst). Returns nil when the instance was never
// labelled, when either endpoint is unknown, or when no per-instance
// store has been initialised for this pair.
//
// This per-instance store is guarded by its own per-shard mutex and is
// only per-operation atomic: it is NOT cross-store consistent with
// [Graph.EdgeCreateCount], [Graph.EdgePropertiesAt], or the adjacency
// layer outside a transaction barrier. A reader correlating this with
// [Graph.EdgeCreateCount] while a multi-CREATE multigraph transaction
// commits can observe a partial cross-store state. To read a consistent
// cross-store view, take a snapshot with [Graph.BeginRead] and resolve every
// correlated read through the [ReadView] that [Graph.ReadAt] returns, releasing
// it with [Graph.EndRead]. (This used to say "bracket the correlated reads in
// Graph.View"; that method was removed by rmp #2344 and the advice was left
// pointing at it — see rmp #2379.) Writers must share ONE transaction record for
// their writes to land at one instant; see [Graph.ApplyAtomically]. Also see
// docs/isolation-design.md.
//
// EdgeLabelsAt is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsAt(src, dst N, idx int64) []string {
	if g.bdata != nil {
		return nil
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgeLabelsAtAsOf(src, dst, idx, g.latestCommitted(&cs))
}

// EdgeLabelsAtAsOf is [Graph.EdgeLabelsAt] as the instance stood at snap. A nil
// snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsAtAsOf(src, dst N, idx int64, snap *Snapshot) []string {
	if g.bdata != nil {
		return nil
	}
	if idx <= 0 {
		return nil
	}
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return nil
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return nil
	}
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeInstanceLabelShardFor(k)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	// Inline for the reason given on [Graph.EdgeLabelsByHandleIDAsOf].
	im := sh.m[k]
	bag, ok := im.get(idx)
	if snap != nil && !sh.v.empty() {
		bag, ok = sh.v.asOfSnap(edgeInstanceKey{pair: k, idx: idx}, bag, ok, snap, snap.startTS, snap.txID)
	}
	if !ok {
		return nil
	}
	out := make([]string, 0, bag.len())
	bag.forEach(func(lid LabelID) {
		if name, ok := g.reg.Resolve(lid); ok {
			out = append(out, name)
		}
	})
	return out
}

// RemoveEdgeInstance discards every per-instance label and property
// for (src, dst) at `idx` so subsequent reads (EdgeLabelsAt /
// EdgePropertiesAt) return empty. Used by DELETE to drop a specific
// logical edge while leaving sibling instances at other indices
// untouched.
//
// RemoveEdgeInstance is safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-ordinal records. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// The error return is a breaking change: RemoveEdgeInstance used to return
// nothing.
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrBackendUnsupported] and changes nothing: the store has no CREATE
// ordinals (D565).
func (g *Graph[N, W]) RemoveEdgeInstance(src, dst N, idx int64) error {
	if g.bdata != nil {
		return unsupportedAt("RemoveEdgeInstance")
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		g.removeEdgeInstanceInfo(src, dst, idx, tx)
		return nil
	})
}

// removeEdgeInstanceInfo is [Graph.RemoveEdgeInstance] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) removeEdgeInstanceInfo(src, dst N, idx int64, tx *writeCtx) {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return
	}
	k := edgeKey{src: srcID, dst: dstID}
	key := edgeInstanceKey{pair: k, idx: idx}
	{
		sh := g.edgeInstanceLabelShardFor(k)
		sh.mu.Lock()
		// EVERY removal tests the record's head before deciding from the present
		// map that there is nothing to drop (rmp #2947); see
		// [Graph.dropHandleRecords].
		if head := sh.v.headStamp(key); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreEdgeTypesOrd, head)
			sh.mu.Unlock()
			return
		}
		if im, ok := sh.m[k]; ok && g.pushInstanceLabelVersion(sh, k, idx, tx) {
			im.del(idx)
			if im.len() == 0 {
				delete(sh.m, k)
			} else {
				sh.m[k] = im
			}
		}
		sh.mu.Unlock()
	}
	{
		sh := g.edgeInstancePropShardFor(k)
		sh.mu.Lock()
		if head := sh.v.headStamp(key); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreEdgePropsOrd, head)
			sh.mu.Unlock()
			return
		}
		if im, ok := sh.m[k]; ok && g.pushInstancePropVersion(sh, k, idx, tx) {
			im.del(idx)
			if im.len() == 0 {
				delete(sh.m, k)
			} else {
				sh.m[k] = im
			}
		}
		sh.mu.Unlock()
	}
}

// edgeInstanceLabelShardFor selects the responsible shard.
func (g *Graph[N, W]) edgeInstanceLabelShardFor(k edgeKey) *edgeInstanceLabelShard {
	return &g.edgeInstStores().labels[uint64(k.src)&(propMapShards-1)]
}
