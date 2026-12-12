package lpg

// edge_handle.go — stable per-edge handle contract and handle-keyed
// per-instance edge metadata stores.
//
// # Stable-handle contract (Stage 1, in-memory)
//
// Every directed edge created through [Graph.AddEdgeH] is assigned a
// stable handle: a uint64 drawn from the per-graph [Graph.edgeHandleSeq]
// counter. The contract on a handle is:
//
//   - Unique per logical edge creation within a graph instance.
//   - Monotone: each [Graph.nextEdgeHandle] returns a strictly larger
//     value than the previous one.
//   - Never reused and never renumbered. Deleting an edge does NOT free
//     its handle for re-allocation, and removing a parallel sibling does
//     NOT shift the surviving edges' handles. The adjacency layer carries
//     the handle in a column parallel to the neighbour slice and copies it
//     verbatim across the slot compaction performed on delete
//     ([adjlist.AdjList.removeOneEdge]).
//   - 0 is reserved as the "no handle" sentinel. Real handles start at 1.
//     A CSR or adjacency slot whose handle is 0 either predates the first
//     AddEdgeH on the graph or belongs to a graph that never used handles.
//
// The handle lets the Cypher read path resolve a parallel edge's
// per-CREATE type and properties by an explicit, delete-stable identity
// (read from [csr.CSR.HandlesSlice] at the edge's CSR position) instead of
// re-deriving the CREATE index positionally from CSR slot order — the
// inference that mis-mapped after a delete compacted the neighbour slice.
//
// # Stores
//
// A relationship's per-CREATE relationship types are its slot's label cell —
// the first type, written by the transaction that created the relationship
// (rmp #3305, edge_slot_instance.go) — plus edgeHandleLabelShards, keyed by
// (edgeKey, handle), for whatever the cell cannot hold: a further type, a type
// beside a different column label, or a type written after creation. A
// relationship's PROPERTIES have no per-handle store: they are the cells of its
// slot in the source node's columnar block (rmp #3137), read and written
// through edge_handle_slot.go.
//
// # Concurrency
//
// The label store is sharded by the src endpoint NodeID (mod propMapShards),
// matching every other per-edge metadata map on [Graph]; each shard's
// RWMutex serialises only writers landing in the same shard, and readers share
// it. The property cells are
// read lock-free from the immutable adjacency entry. All exported methods here
// are safe for concurrent use.
//
// # Stage 2 (not in this stage)
//
// Stage 2 makes the handle durable: the handle column is persisted in the
// WAL and snapshot so a recovered edge keeps its identity across a reopen
// (closing the parallel-typed-edge-collapse-on-recovery bug). The handle
// source counter is also persisted so handles stay monotone across
// restarts. A later stage substitutes a process-global uint64 Id for the
// per-graph [Graph.edgeHandleSeq] source so node and edge identities share
// one space; the per-edge metadata stores key by that Id unchanged.

import (
	"context"
	"errors"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// ErrEdgeHandleNotFound is returned by every live by-handle write of [Graph]
// and [WriteView] — [Graph.SetEdgePropertyByHandle], [Graph.DelEdgePropertyByHandle],
// [Graph.SetEdgeLabelByHandle], [Graph.RemoveEdgeInstanceByHandle], their
// NodeID-keyed duals and their [WriteView] forms — when no adjacency slot of the
// directed pair carries the handle: the handle is 0 (the no-handle sentinel),
// an endpoint is unknown to the mapper, the handle was never minted, its
// relationship was removed, or it belongs to another pair (rmp #3137). A
// relationship's properties are the cells of its slot, so such a write has
// nowhere to land; it is refused instead of being dropped in silence.
//
// The refused call changes nothing. The returned error wraps
// ErrEdgeHandleNotFound and names the handle; match it with [errors.Is]. It is
// NOT retryable: the same call fails again until a relationship with that handle
// exists on the pair. Inside a transaction the caller decides the outcome, as
// for any other error a write returns; store/txn refuses the whole commit.
//
// The WAL replay of store/recovery does not use the checked writes: a frame
// naming a missing slot is skipped and counted there, so a store written by an
// earlier build stays openable.
var ErrEdgeHandleNotFound = errors.New("lpg: no relationship of the pair carries the edge handle")

// edgeHandleLabelShard holds the per-(src, dst, handle) label sets. The
// innermost per-handle set is the compact tiered [labelBag] (sprint 221,
// #1633), stored by value, so a 1-2-label edge handle pays a small slice
// instead of a ~300 B Go map.
type edgeHandleLabelShard struct {
	m map[edgeKey]instMap[uint64, labelBag]
	// v indexes the pre-image chains of the instances a writer has touched, so
	// a reader can reconstruct one instance's type set as of its own start
	// timestamp (rmp #2291). Keyed by (pair, handle) rather than by pair, so a
	// write copies ONE instance's small bag instead of the whole pair's inner
	// map — O(1) against O(parallel edges) per write.
	v sideVersions[edgeHandleKey, labelBag]
	// mu guards m and v. Every writer takes it exclusively; the pure as-of
	// readers take it shared, so concurrent CSR column builders resolving
	// edge types do not queue behind one another on a shard (rmp #3292).
	mu sync.RWMutex
}

// edgeHandleLabelShardFor selects the responsible label shard for k.
func (g *Graph[N, W]) edgeHandleLabelShardFor(k edgeKey) *edgeHandleLabelShard {
	return &g.edgeInstStores().handles[uint64(k.src)&(propMapShards-1)]
}

// AnyEdgeHandlePropertyEverWritten reports whether an edge property has EVER
// been written to this graph, through any surface. It is a one-way latch, not a
// live count: it is set before the first such write becomes visible and is
// never cleared, so a later delete, transaction abort or vacuum leaves it true
// even though no property remains.
//
// It answers exactly one question — "can [Graph.EdgePropertiesByHandle] and
// its variants possibly return anything?" — so a caller whose only use for the
// by-handle map is to discover that it is empty can skip the read entirely.
// A false result is a proof of absence; a true result is not a proof of
// presence, so it must never be used to report that a property EXISTS. Read it
// with that asymmetry in mind: false is exact, true is conservative.
//
// A relationship's properties are the cells of its adjacency slot (rmp #3137),
// which the per-pair writers ([Graph.SetEdgeProperty], the fused append, the
// snapshot restore) fill as well as the by-handle ones, so every edge-property
// writer latches it. It stays false only on a graph that has never held an edge
// property (rmp #2387).
//
// AnyEdgeHandlePropertyEverWritten is safe for concurrent use and takes no
// lock.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) AnyEdgeHandlePropertyEverWritten() bool {
	if g.bdata != nil {
		return true // the store may hold relationship properties; never skip the read
	}
	return g.anyHandleProp.Load()
}

// edgeHandleLabelForWrite reports whether the edge identified by handle on the
// directed (srcID, dstID) pair carries lid in the STORED store, and whether a
// handle-keyed label record exists for it at all, for a write by tx that
// decides from the answer.
//
// known is false when handle is the 0 sentinel or no label was ever recorded
// against it — the caller must then fall back to another source of the
// relationship type rather than read the absence as "does not carry lid".
//
// It first tests the record's head, under the same lock, and reports ok=false —
// the conflict recorded on tx — when tx may not build on it (ACID audit round 6,
// finding C1). A nil tx never conflicts. It is allocation-free and LabelID-level,
// unlike [Graph.EdgeLabelsByHandleID], which a per-slot walk over a hub's
// adjacency cannot pay (rmp #2241).
//
// Safe for concurrent use.
func (g *Graph[N, W]) edgeHandleLabelForWrite(srcID, dstID graph.NodeID, handle uint64, lid LabelID, tx *writeCtx) (has, known, ok bool) {
	if handle == 0 {
		return false, false, true
	}
	var bag labelBag
	var rec bool
	if g.handleTypesInMap() { // else no record and no version: nothing to test
		k := edgeKey{src: srcID, dst: dstID}
		sh := g.edgeHandleLabelShardFor(k)
		sh.mu.Lock()
		if head := sh.v.headStamp(edgeHandleKey{pair: k, handle: handle}); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreEdgeTypesHandle, head)
			sh.mu.Unlock()
			return false, false, false
		}
		bag, rec = g.handleLabelBagAsOf(sh, k, handle, nil)
		sh.mu.Unlock()
	}
	// The slot's own instance type (rmp #3305), read from the stored entry:
	// every caller has claimed srcID's adjacency first, so no other
	// transaction's uncommitted cell can be in it.
	if il, inSlot := g.slotInstanceAsOf(srcID, dstID, handle, nil); inSlot {
		return il == lid || bag.has(lid), true, true
	}
	if !rec {
		return false, false, true
	}
	return bag.has(lid), true, true
}

// edgeHandleHasLabelAsOf reports whether the edge identified by handle on the
// directed (srcID, dstID) pair carries lid as the instance stood at snap, and
// whether a handle-keyed label record existed for it; see
// [Graph.edgeHandleLabelForWrite] for what known means.
func (g *Graph[N, W]) edgeHandleHasLabelAsOf(srcID, dstID graph.NodeID, handle uint64, lid LabelID, snap *Snapshot) (has, known bool) {
	if handle == 0 {
		return false, false
	}
	il, inSlot := g.slotInstanceAsOf(srcID, dstID, handle, snap)
	if inSlot && il == lid {
		return true, true
	}
	has, known = g.handleMapHasLabelAsOf(srcID, dstID, handle, lid, snap)
	return has, known || inSlot
}

// handleMapHasLabelAsOf is [Graph.edgeHandleHasLabelAsOf] for the per-handle
// map alone, for a caller that has read the slot's cell already.
func (g *Graph[N, W]) handleMapHasLabelAsOf(srcID, dstID graph.NodeID, handle uint64, lid LabelID, snap *Snapshot) (has, known bool) {
	if handle == 0 || !g.handleTypesInMap() {
		return false, false
	}
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeHandleLabelShardFor(k)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	bag, ok := g.handleLabelBagAsOf(sh, k, handle, snap)
	if !ok {
		return false, false
	}
	return bag.has(lid), true
}

// HasEdgeHandleLabelRecordByID reports whether the by-handle label store holds a
// relationship-type record for handle on the directed (srcID, dstID) pair.
//
// It is the presence question on its own, without the types: a slot WITHOUT a
// record is COLUMN-TYPED — its relationship type lives in the adjacency label
// column and [Graph.ForEachSlotRelTypeByID] is what reads it — while a slot WITH
// one has the record as its authority. [Graph.slotCarriesType] applies exactly
// that precedence, so a caller classifying slots must ask the same question or the
// two will disagree about which source owns a slot.
//
// It exists because the alternative probe — calling [Graph.EdgeLabelsByHandle] and
// testing the result for emptiness — resolves every id to a name and allocates a
// []string per slot, which a per-slot classification sweep over a whole graph
// cannot pay. This allocates nothing and takes one map lookup under the pair's
// shard read lock. It also needs no Mapper round-trip, taking NodeIDs directly.
//
// HasEdgeHandleLabelRecordByID is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasEdgeHandleLabelRecordByID(srcID, dstID graph.NodeID, handle uint64) bool {
	if g.bdata != nil {
		rel, _, found := g.bRel(nil, nil, srcID, dstID, handle, false)
		return found && rel.Type != ""
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.HasEdgeHandleLabelRecordByIDAsOf(srcID, dstID, handle, g.latestCommitted(&cs))
}

// HasEdgeHandleLabelRecordByIDAsOf is [Graph.HasEdgeHandleLabelRecordByID] as
// the store stood at snap. The precedence it feeds — a slot WITH a record is
// handle-typed, one WITHOUT is column-typed — must be resolved at the reader's
// own instant, or a reader from before a CREATE would classify a slot by a
// record that did not exist for it.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasEdgeHandleLabelRecordByIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) bool {
	if g.bdata != nil {
		rel, _, found := g.bRel(snap, nil, srcID, dstID, handle, false)
		return found && rel.Type != ""
	}
	if handle == 0 {
		return false
	}
	if _, inSlot := g.slotInstanceAsOf(srcID, dstID, handle, snap); inSlot {
		return true
	}
	if !g.handleTypesInMap() {
		return false
	}
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeHandleLabelShardFor(k)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	_, ok := g.handleLabelBagAsOf(sh, k, handle, snap)
	return ok
}

// SetEdgeLabelByHandle attaches name to the directed edge identified by
// the stable handle on the (src, dst) pair. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of src towards dst
// carries handle: handle 0 (the no-handle sentinel), an endpoint unknown to the
// mapper, or a handle of no relationship of the pair.
//
// SetEdgeLabelByHandle is safe for concurrent use.//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgeLabelByHandle used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-handle types. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgeLabelByHandle(src, dst N, handle uint64, name string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			rel, err := bwHandle(ctx, w, src, dst, handle)
			if err != nil {
				return err
			}
			return bwSetRelLabel(rel, true, name)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error { return g.setEdgeLabelByHandleInfo(src, dst, handle, name, tx) })
}

// setEdgeLabelByHandleInfo is [Graph.SetEdgeLabelByHandle] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
//
// It refuses with an error wrapping [ErrEdgeHandleNotFound], changing nothing,
// when no slot of src towards dst carries handle; see [Graph.requireEdgeSlot].
func (g *Graph[N, W]) setEdgeLabelByHandleInfo(src, dst N, handle uint64, name string, tx *writeCtx) error {
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	srcID, okS := g.adj.Mapper().Lookup(src)
	dstID, okD := g.adj.Mapper().Lookup(dst)
	if !okS || !okD {
		return edgeHandleNotFound(handle)
	}
	if err := g.requireEdgeSlot(srcID, dstID, handle, tx); err != nil {
		return err
	}
	return g.setEdgeLabelByHandleRaw(srcID, dstID, handle, name, tx)
}

// setEdgeLabelByHandleRaw records name for handle on the directed pair (srcID,
// dstID) inside tx WITHOUT testing that a slot carries handle. It is the body of
// [Graph.setEdgeLabelByHandleInfo] once the slot test has passed, and the WAL
// replay primitive ([Graph.replayEdgeLabelByHandle]), which must keep accepting
// a frame for a handle no slot carries, as the build that wrote the frame did.
func (g *Graph[N, W]) setEdgeLabelByHandleRaw(srcID, dstID graph.NodeID, handle uint64, name string, tx *writeCtx) error {
	return g.setEdgeLabelByHandleMode(srcID, dstID, handle, name, false, tx)
}

// setEdgeLabelByHandleMode records name for handle on the directed pair (srcID,
// dstID) inside tx, in the slot's cell or the per-handle map
// ([Graph.setHandleTypeRaw]; force is the replay and restore form). It moves
// [Graph.TopoGeneration] only once the write is fully published, and only when
// the type set changed: the derived edge-label set is inside its scope
// (rmp #2255), and rmp #2151 established that the epoch must move after the
// write it announces. Re-asserting a recorded type — every MERGE that binds an
// existing relationship (cypher/exec/merge_relationship.go) — must not bump it,
// or the forward/reverse CSR pair cache would be rebuilt for nothing.
func (g *Graph[N, W]) setEdgeLabelByHandleMode(srcID, dstID graph.NodeID, handle uint64, name string, force bool, tx *writeCtx) error {
	if handle == 0 {
		return nil
	}
	if g.setHandleTypeRaw(srcID, dstID, handle, g.reg.intern(name), force, tx) {
		g.topoGeneration.Add(1)
	}
	return nil
}

// EdgeLabelsByHandle returns the labels recorded for the edge identified
// by handle on the (src, dst) pair. Returns nil when handle is 0, the
// handle was never labelled, either endpoint is unknown, or no handle
// store has been initialised for this pair.
//
// Like the (src, dst, idx) instance stores, this handle store is guarded
// by its own per-shard mutex and is only per-operation atomic: it is NOT
// cross-store consistent with [Graph.EdgeCreateCount],
// [Graph.EdgePropertiesByHandle], or the adjacency layer outside a
// transaction barrier. To read a consistent cross-store view, take a
// snapshot with [Graph.BeginRead] and resolve every correlated read
// through the [ReadView] that [Graph.ReadAt] returns, releasing it with
// [Graph.EndRead]. (This used to say "bracket the correlated reads in
// Graph.View"; that method was removed by rmp #2344 and the advice was
// left pointing at it — see rmp #2379.) Writers must share ONE
// transaction record for their writes to land at one instant; see
// [Graph.ApplyAtomically]. Also see docs/isolation-design.md.
//
// EdgeLabelsByHandle is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandle(src, dst N, handle uint64) []string {
	if g.bdata != nil {
		rel, _, found := g.bRelKeyed(nil, nil, src, dst, handle, false)
		return relLabels(rel, found)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgeLabelsByHandleAsOf(src, dst, handle, g.latestCommitted(&cs))
}

// EdgeLabelsByHandleAsOf is [Graph.EdgeLabelsByHandle] as the instance stood at
// snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandleAsOf(src, dst N, handle uint64, snap *Snapshot) []string {
	if g.bdata != nil {
		rel, _, found := g.bRelKeyed(snap, nil, src, dst, handle, false)
		return relLabels(rel, found)
	}
	if handle == 0 {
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
	return g.EdgeLabelsByHandleIDAsOf(srcID, dstID, handle, snap)
}

// SetEdgePropertyByHandle records key=value for the edge identified by
// handle on the (src, dst) pair: it writes the cell of that relationship's
// adjacency slot and no other (rmp #3137). It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of src towards dst
// carries handle: handle 0, an endpoint unknown to the mapper, or a handle of
// no relationship of the pair. Returns any error returned by the
// installed [SchemaValidator]; when the validator rejects the write the
// graph state is left unchanged.
//
// SetEdgePropertyByHandle is safe for concurrent use.//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src's adjacency entry: the write
// rebuilds that entry, so its unit of conflict is the source node. The refusal
// is retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgePropertyByHandle(src, dst N, handle uint64, key string, value PropertyValue) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
				return err
			}
			return w.SetRelProperty(ctx, handle, key, value)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.setEdgePropertyByHandleInfo(src, dst, handle, key, value, tx)
	})
}

// setEdgePropertyByHandleInfo is [Graph.SetEdgePropertyByHandle] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) setEdgePropertyByHandleInfo(src, dst N, handle uint64, key string, value PropertyValue, tx *writeCtx) error {
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	if v := g.validator.load(); v != nil {
		if err := v.Validate(key, value); err != nil {
			return err
		}
	}
	srcID, okS := g.adj.Mapper().Lookup(src)
	dstID, okD := g.adj.Mapper().Lookup(dst)
	if !okS || !okD {
		return edgeHandleNotFound(handle)
	}
	return g.setEdgePropertyBySlot(srcID, dstID, handle, g.pkeys.intern(key), value, tx)
}

// EdgePropertiesByHandle returns the property map of the edge identified by
// handle on the (src, dst) pair: the cells of that relationship's adjacency
// slot (rmp #3137). Returns nil when handle is 0, either endpoint is unknown,
// no slot of src towards dst carries handle, or the relationship carries no
// property. The map is freshly allocated and owned by the caller.
//
// The cells are read from one immutable adjacency entry, so the map is
// consistent with that entry's topology; it is NOT cross-store consistent
// with [Graph.EdgeCreateCount] or [Graph.EdgeLabelsByHandle] outside a
// transaction barrier. To read a consistent cross-store view, take a
// snapshot with [Graph.BeginRead] and resolve every correlated read
// through the [ReadView] that [Graph.ReadAt] returns, releasing it with
// [Graph.EndRead]. (This used to say "bracket the correlated reads in
// Graph.View"; that method was removed by rmp #2344 and the advice was
// left pointing at it — see rmp #2379.) Writers must share ONE
// transaction record for their writes to land at one instant; see
// [Graph.ApplyAtomically]. Also see docs/isolation-design.md.
//
// EdgePropertiesByHandle is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandle(src, dst N, handle uint64) map[string]PropertyValue {
	if g.bdata != nil {
		_, props, _ := g.bRelKeyed(nil, nil, src, dst, handle, true)
		return props
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgePropertiesByHandleAsOf(src, dst, handle, g.latestCommitted(&cs))
}

// EdgePropertiesByHandleAsOf is [Graph.EdgePropertiesByHandle] as the instance
// stood at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandleAsOf(src, dst N, handle uint64, snap *Snapshot) map[string]PropertyValue {
	if g.bdata != nil {
		_, props, _ := g.bRelKeyed(snap, nil, src, dst, handle, true)
		return props
	}
	if handle == 0 {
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
	return g.EdgePropertiesByHandleIDAsOf(srcID, dstID, handle, snap)
}

// EdgePropertyByHandle returns the value recorded under key for the edge
// identified by handle on the (src, dst) pair. The boolean reports whether that
// instance carries the key; it is false when handle is 0, either endpoint is
// unknown, the key was never interned, or the instance has no record for it.
//
// It is the SINGLE-KEY dual of [Graph.EdgePropertiesByHandle] — same shard, same
// instance bag, same value — for a caller that needs one property and would
// otherwise allocate the whole map to read one cell. See
// [Graph.EdgePropertyByHandleIDAsOf] for the equivalence argument and the
// cross-store consistency caveat that applies to every by-handle read.
//
// EdgePropertyByHandle is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertyByHandle(src, dst N, handle uint64, key string) (PropertyValue, bool) {
	if g.bdata != nil {
		_, props, _ := g.bRelKeyed(nil, nil, src, dst, handle, true)
		v, ok := props[key]
		return v, ok
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgePropertyByHandleAsOf(src, dst, handle, key, g.latestCommitted(&cs))
}

// EdgePropertyByHandleAsOf is [Graph.EdgePropertyByHandle] as the instance stood
// at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertyByHandleAsOf(src, dst N, handle uint64, key string, snap *Snapshot) (PropertyValue, bool) {
	if g.bdata != nil {
		_, props, _ := g.bRelKeyed(snap, nil, src, dst, handle, true)
		v, ok := props[key]
		return v, ok
	}
	if handle == 0 {
		return PropertyValue{}, false
	}
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return PropertyValue{}, false
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return PropertyValue{}, false
	}
	return g.EdgePropertyByHandleIDAsOf(srcID, dstID, handle, key, snap)
}

// FirstEdgeHandle returns the stable handle stamped on the FIRST adjacency
// slot from src to dst — the slot a subsequent [Graph.RemoveEdge] would
// remove, because [adjlist.AdjList.RemoveEdge] removes the lowest-indexed
// occurrence and compacts the handle column in lock-step. The boolean
// reports whether such a slot exists AND carries a non-zero handle; it is
// false when either endpoint is unknown, no src→dst edge exists, or the
// matched slot has the 0 "no handle" sentinel (a pre-Stage-2 edge).
//
// It lets the write-query transaction-undo log capture the identity of the
// exact parallel edge instance a DELETE is about to remove, so the inverse
// can re-add that instance with its ORIGINAL handle (via
// [Graph.AddEdgeHIfAbsent]) and the surviving siblings keep theirs — fully
// reverting an "remove one parallel edge, then fail a later row" rollback
// without renumbering any handle. See cypher/undo_record.go.
//
// FirstEdgeHandle reads an immutable adjacency snapshot ([adjlist.AdjList.LoadEntryH])
// and allocates nothing; it is safe for concurrent use under the same
// lock-free contract as [Graph.EdgeWeight].
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) FirstEdgeHandle(src, dst N) (uint64, bool) {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.FirstEdgeHandleAsOf(src, dst, g.latestCommitted(&cs))
}

// FirstEdgeHandleAsOf is [Graph.FirstEdgeHandle] as the pair stood at snap. A
// nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
func (g *Graph[N, W]) FirstEdgeHandleAsOf(src, dst N, snap *Snapshot) (uint64, bool) {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return 0, false
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return 0, false
	}
	v := g.EntryViewAsOf(srcID, snap)
	neighbours, handles := v.Neighbours, v.Handles
	if handles == nil {
		return 0, false
	}
	for i, nb := range neighbours {
		if nb == dstID {
			if i < len(handles) && handles[i] != 0 {
				return handles[i], true
			}
			return 0, false
		}
	}
	return 0, false
}

// AppendEdgeHandles appends to buf the stable handle of every adjacency slot
// from src to dst, in slot order, one entry per slot, and returns the extended
// slice. A slot without a handle contributes the 0 "no handle" sentinel, so the
// number of appended entries is always the number of stored src→dst edges. It
// appends nothing when either endpoint is unknown or no src→dst edge exists.
//
// It is the per-INSTANCE enumerator [Graph.FirstEdgeHandle] is not: a caller that
// must visit every parallel relationship between a pair — MERGE's match path,
// which binds one row per matching instance — reads each instance's identity
// here instead of collapsing the pair onto its first slot.
//
// AppendEdgeHandles reads the same immutable adjacency snapshot as
// [Graph.FirstEdgeHandle], allocates only when buf must grow, and is safe for
// concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) AppendEdgeHandles(src, dst N, buf []uint64) []uint64 {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.AppendEdgeHandlesAsOf(src, dst, buf, g.latestCommitted(&cs))
}

// AppendEdgeHandlesAsOf is [Graph.AppendEdgeHandles] resolved at s. A nil s
// reads the stored entry, including uncommitted writes.
//
// Safe for concurrent use.
func (g *Graph[N, W]) AppendEdgeHandlesAsOf(src, dst N, buf []uint64, s *Snapshot) []uint64 {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return buf
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return buf
	}
	v := g.EntryViewAsOf(srcID, s)
	for i, nb := range v.Neighbours {
		if nb != dstID {
			continue
		}
		var h uint64
		if i < len(v.Handles) {
			h = v.Handles[i]
		}
		buf = append(buf, h)
	}
	return buf
}

// DelEdgePropertyByHandle removes exactly key from the edge identified by
// handle on the (src, dst) pair — the cell of that relationship's adjacency
// slot — leaving every other property of that relationship, and every sibling
// slot of the same pair, untouched. It is a no-op that takes no claim when the
// relationship does not carry key. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of src towards dst
// carries handle: handle 0 (the no-handle sentinel), an endpoint unknown to
// the mapper, or a handle of no relationship of the pair.
//
// It is the single-key analogue of [Graph.RemoveEdgeInstanceByHandle] (which
// drops ALL of a handle's labels and properties): a Cypher REMOVE r.x or
// SET r.x = null on one parallel edge must delete only x from that one
// instance, not the whole instance.
//
// DelEdgePropertyByHandle is safe for concurrent use.//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such token can exist,
// and the WAL-backed store refuses the same call. The error return is a
// breaking change: DelEdgePropertyByHandle used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src's adjacency entry. The refusal
// is retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) DelEdgePropertyByHandle(src, dst N, handle uint64, key string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
				return err
			}
			return w.RemoveRelProperty(ctx, handle, key)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.delEdgePropertyByHandleInfo(src, dst, handle, key, tx)
	})
}

// delEdgePropertyByHandleInfo is [Graph.DelEdgePropertyByHandle] with an explicit write transaction; tx is
// nil for a direct Go-API mutation, which is committed the instant it is made
// and takes no conflict check. See [writeCtx].
//
// It returns an error wrapping [ErrEdgeHandleNotFound] when no slot carries
// handle, and nil otherwise: a conflict refusal is recorded on tx.
func (g *Graph[N, W]) delEdgePropertyByHandleInfo(src, dst N, handle uint64, key string, tx *writeCtx) error {
	srcID, okS := g.adj.Mapper().Lookup(src)
	dstID, okD := g.adj.Mapper().Lookup(dst)
	if !okS || !okD {
		return edgeHandleNotFound(handle)
	}
	return g.delEdgePropertyByHandleIDInfo(srcID, dstID, handle, key, tx)
}

// RemoveEdgeInstanceByHandle discards every per-handle label and every
// property of (src, dst) at handle, so subsequent reads (EdgeLabelsByHandle /
// EdgePropertiesByHandle) return empty, while the relationship's adjacency slot
// stays. The handle-keyed analogue of [Graph.RemoveEdgeInstance]; sibling
// handles are untouched. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of src towards dst
// carries handle: handle 0 (the no-handle sentinel), an endpoint unknown to the
// mapper, or a handle of no relationship of the pair.
//
// RemoveEdgeInstanceByHandle is safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-handle types or,
// when the relationship carries a property or a type in its slot's label cell
// (rmp #3305), on src's adjacency entry. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// The error return is a breaking change: RemoveEdgeInstanceByHandle used to
// return nothing.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveEdgeInstanceByHandle(src, dst N, handle uint64) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
				return err
			}
			return bwClearRelProperties(ctx, w, handle)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.removeEdgeInstanceByHandleInfo(src, dst, handle, tx)
	})
}

// removeEdgeInstanceByHandleInfo is [Graph.RemoveEdgeInstanceByHandle] inside
// write transaction tx; tx is nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
//
// It returns an error wrapping [ErrEdgeHandleNotFound], before any state
// changes, when no slot carries handle, and nil otherwise: a conflict refusal
// is recorded on tx.
func (g *Graph[N, W]) removeEdgeInstanceByHandleInfo(src, dst N, handle uint64, tx *writeCtx) error {
	srcID, okS := g.adj.Mapper().Lookup(src)
	dstID, okD := g.adj.Mapper().Lookup(dst)
	if !okS || !okD {
		return edgeHandleNotFound(handle)
	}
	if err := g.requireEdgeSlot(srcID, dstID, handle, tx); err != nil {
		return err
	}
	g.removeEdgeInstanceByHandleRaw(srcID, dstID, handle, false, tx)
	return nil
}

// removeEdgeInstanceByHandleRaw drops handle's relationship types and clears
// its slot's properties on the directed pair (srcID, dstID) inside tx, WITHOUT
// testing that a slot carries handle: with none, the types are still dropped
// and the property clear changes nothing. It serves the removal of a slot
// ([Graph.removeArcInfo], which has located it) and the WAL replay
// ([Graph.replayRemoveEdgeInstanceByHandle]), which must keep the behaviour of
// the build that wrote the frame.
func (g *Graph[N, W]) removeEdgeInstanceByHandleRaw(srcID, dstID graph.NodeID, handle uint64, slotGoes bool, tx *writeCtx) {
	if handle == 0 {
		return
	}
	g.dropHandleLabelRecord(edgeKey{src: srcID, dst: dstID}, handle, tx)
	if tx.doomed() || slotGoes {
		// A slot being removed takes its cell and its properties with it.
		return
	}
	// The instance type held in the slot's cell (rmp #3305).
	if g.clearSlotInstance(srcID, dstID, handle, tx) {
		g.topoGeneration.Add(1)
	}
	if tx.doomed() {
		return
	}
	g.clearEdgePropertiesBySlot(srcID, dstID, handle, tx)
}

// dropHandleLabelRecord removes handle's relationship types stored under the
// directed pair k, recording a version so a concurrent snapshot and a rollback
// both see the pre-image. A store holding any record for the pair is versioned
// even when handle carries none.
//
// It does not touch the relationship's properties: they are the cells of its
// slot, which a slot removal drops with the slot ([Graph.removeArcInfo]) and
// [Graph.clearEdgePropertiesBySlot] clears while the slot stays.
func (g *Graph[N, W]) dropHandleLabelRecord(k edgeKey, handle uint64, tx *writeCtx) {
	key := edgeHandleKey{pair: k, handle: handle}
	sh := g.edgeHandleLabelShardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	// EVERY removal tests the record's head before deciding from the present
	// map that there is nothing to drop: a peer's uncommitted removal makes
	// the record look absent, and its rollback would restore it under this
	// removal (rmp #2947; for every transaction since ACID audit round 6,
	// finding C1).
	if head := sh.v.headStamp(key); tx.conflicts(head) {
		_ = tx.conflictErr(mvcc.StoreEdgeTypesHandle, head)
		return
	}
	if im, ok := sh.m[k]; ok {
		if g.pushHandleLabelVersion(sh, k, handle, tx) {
			im.del(handle)
			if im.len() == 0 {
				delete(sh.m, k)
			} else {
				sh.m[k] = im
			}
		}
	}
}
