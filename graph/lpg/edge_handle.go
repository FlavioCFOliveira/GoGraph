package lpg

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph"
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

	return true // the store may hold relationship properties; never skip the read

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

	rel, _, found := g.bRel(nil, nil, srcID, dstID, handle, false)
	return found && rel.Type != ""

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

	rel, _, found := g.bRel(snap, nil, srcID, dstID, handle, false)
	return found && rel.Type != ""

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

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		rel, err := bwHandle(ctx, w, src, dst, handle)
		if err != nil {
			return err
		}
		return bwSetRelLabel(rel, true, name)
	})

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

	rel, _, found := g.bRelKeyed(nil, nil, src, dst, handle, false)
	return relLabels(rel, found)

}

// EdgeLabelsByHandleAsOf is [Graph.EdgeLabelsByHandle] as the instance stood at
// snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandleAsOf(src, dst N, handle uint64, snap *Snapshot) []string {

	rel, _, found := g.bRelKeyed(snap, nil, src, dst, handle, false)
	return relLabels(rel, found)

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

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.SetRelProperty(ctx, handle, key, value)
	})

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

	_, props, _ := g.bRelKeyed(nil, nil, src, dst, handle, true)
	return props

}

// EdgePropertiesByHandleAsOf is [Graph.EdgePropertiesByHandle] as the instance
// stood at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandleAsOf(src, dst N, handle uint64, snap *Snapshot) map[string]PropertyValue {

	_, props, _ := g.bRelKeyed(snap, nil, src, dst, handle, true)
	return props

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

	_, props, _ := g.bRelKeyed(nil, nil, src, dst, handle, true)
	v, ok := props[key]
	return v, ok

}

// EdgePropertyByHandleAsOf is [Graph.EdgePropertyByHandle] as the instance stood
// at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertyByHandleAsOf(src, dst N, handle uint64, key string, snap *Snapshot) (PropertyValue, bool) {

	_, props, _ := g.bRelKeyed(snap, nil, src, dst, handle, true)
	v, ok := props[key]
	return v, ok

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

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.RemoveRelProperty(ctx, handle, key)
	})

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

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return bwClearRelProperties(ctx, w, handle)
	})

}
