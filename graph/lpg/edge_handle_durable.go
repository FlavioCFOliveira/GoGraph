package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// AddEdgeHIfAbsent inserts a directed edge (src, dst, w) stamped with the
// explicit stable `handle`, but only when no edge with that handle already
// exists on the (src, dst) pair ([Graph.HasEdgeHandle]). When the handle is
// already present the call is a no-op and returns (false, nil): the edge
// was loaded by the snapshot or applied by an earlier WAL frame, so
// re-inserting it would create a spurious parallel duplicate. When the
// handle is absent the edge is inserted via the explicit-handle adjacency
// path ([adjlist.AdjList.AddEdgeH]) and the call returns (true, nil).
//
// AddEdgeHIfAbsent is the replay primitive that makes snapshot + full-WAL
// recovery idempotent without a second live-handle index. It does NOT
// advance the handle counter — the handle is supplied by the durable
// record, not freshly minted; [Graph.SeedEdgeHandle] re-seeds the counter
// once after replay.
//
// A handle of 0 is treated as "no durable identity" and falls back to a
// plain [Graph.AddEdge] so a pre-Stage-2 WAL frame (which carried no
// handle) still replays. AddEdgeHIfAbsent is NOT safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947) and claims both
// existing endpoints as [Graph.AddEdge] does: it refuses with an error wrapping
// [ErrDirectWriteConflict], and changes nothing, while another transaction holds
// an uncommitted write on either endpoint's adjacency. The refusal is retryable.
// See [ErrDirectWriteConflict]. Inside a transaction
// ([WriteView.AddEdgeHIfAbsent], the path a durable store commit takes) the same
// claims, and the adjacency's refusal of any write over another transaction's
// uncommitted entry, refuse it with a [*mvcc.Conflict] that dooms that
// transaction instead.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeHIfAbsent(src, dst N, w W, handle uint64) (inserted bool, err error) {

	wt := w
	err = g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		inserted, err = bwAddEdgeHIfAbsent(ctx, w, src, dst, wt, handle)
		return err
	})
	return inserted && err == nil, err

}

// EdgeLabelsByHandleID returns the labels recorded for the edge identified
// by `handle` on the directed (srcID, dstID) NodeID pair, resolving NodeIDs
// directly rather than through the natural key. It is the NodeID-keyed
// dual of [Graph.EdgeLabelsByHandle] used by the snapshot writer, which
// walks the adjacency by NodeID and must not pay a Resolve→Lookup round
// trip per handle. Returns nil when handle is 0, the handle was never
// labelled, or no handle store exists for the pair.
//
// EdgeLabelsByHandleID is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandleID(srcID, dstID graph.NodeID, handle uint64) []string {

	rel, _, found := g.bRel(nil, nil, srcID, dstID, handle, false)
	return relLabels(rel, found)

}

// EdgeLabelsByHandleIDAsOf is [Graph.EdgeLabelsByHandleID] as the instance
// stood at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) []string {

	rel, _, found := g.bRel(snap, nil, srcID, dstID, handle, false)
	return relLabels(rel, found)

}

// EdgePropertiesByHandleID returns the property map of the edge identified by
// `handle` on the directed (srcID, dstID) NodeID pair: the cells of its
// adjacency slot (rmp #3137). It is the NodeID-keyed dual of
// [Graph.EdgePropertiesByHandle] used by the snapshot writer. Returns nil when
// handle is 0, no slot of srcID towards dstID carries handle, or the
// relationship carries no property.
//
// EdgePropertiesByHandleID is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandleID(srcID, dstID graph.NodeID, handle uint64) map[string]PropertyValue {

	_, props, _ := g.bRel(nil, nil, srcID, dstID, handle, true)
	return props

}

// EdgePropertiesByHandleIDAsOf is [Graph.EdgePropertiesByHandleID] as the
// instance stood at snap. A nil snapshot reads the current value; see
// snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) map[string]PropertyValue {

	_, props, _ := g.bRel(snap, nil, srcID, dstID, handle, true)
	return props

}

// EdgePropertyByHandleIDAsOf returns the value recorded under key for the edge
// identified by handle on the directed (srcID, dstID) NodeID pair, as the
// instance stood at snap. A nil snapshot reads the current value. The boolean
// reports whether the instance carries that key at all; it is false when handle
// is 0, the key name was never interned, no slot carries handle, or the slot
// carries no value for the key.
//
// It is the SINGLE-KEY dual of [Graph.EdgePropertiesByHandleIDAsOf] and returns
// exactly the PropertyValue that map would hold under key: the two read the same
// cell of the same slot of the same entry version, and differ only in that this
// one reads one cell instead of enumerating the slot. The map builder drops a
// cell whose PropertyKeyID does not resolve to a name; this one starts from the
// name and fails when it is not interned, which is the same set of keys viewed
// from the other side of the registry. It exists so a caller that needs ONE property of a bound parallel
// instance does not allocate the whole map to read one cell (rmp #2388).
//
// EdgePropertyByHandleIDAsOf is safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertyByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, key string, snap *Snapshot) (PropertyValue, bool) {

	_, props, _ := g.bRel(snap, nil, srcID, dstID, handle, true)
	v, ok := props[key]
	return v, ok

}

// SetEdgeLabelByHandleID attaches `name` to the edge identified by `handle`
// on the directed (srcID, dstID) NodeID pair, resolving by NodeID rather
// than natural key. It is the NodeID-keyed dual of
// [Graph.SetEdgeLabelByHandle] used by the snapshot/WAL recovery path,
// which has already restored the mapper by NodeID and must not pay a
// Resolve→Lookup round trip. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of srcID towards
// dstID carries handle (handle 0 included).
//
// SetEdgeLabelByHandleID is safe for concurrent use.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgeLabelByHandleID used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-handle types. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgeLabelByHandleID(srcID, dstID graph.NodeID, handle uint64, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		rel, err := bwHandleID(ctx, w, srcID, dstID, handle)
		if err != nil {
			return err
		}
		return bwSetRelLabel(rel, true, name)
	})

}

// SetEdgePropertyByHandleID records key=value on the edge identified by
// `handle` on the directed (srcID, dstID) NodeID pair. It is the
// NodeID-keyed dual of [Graph.SetEdgePropertyByHandle] used by the
// snapshot/WAL recovery path. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of srcID towards
// dstID carries handle (handle 0 included).
//
// This method is intentionally called only by the snapshot/WAL recovery
// path and bypasses the SchemaValidator: values replayed here were
// validated at the time of the original write and must not fail during
// recovery.
//
// SetEdgePropertyByHandleID is safe for concurrent use.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgePropertyByHandleID used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on srcID's adjacency entry. The
// refusal is retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandleID(ctx, w, srcID, dstID, handle); err != nil {
			return err
		}
		return w.SetRelProperty(ctx, handle, key, value)
	})

}

// DelEdgePropertyByHandleID removes exactly key from the edge identified by
// `handle` on the directed (srcID, dstID) NodeID pair: the cell of its
// adjacency slot. It
// is the NodeID-keyed dual of [Graph.DelEdgePropertyByHandle], provided for
// parity with the other durable NodeID-keyed setters; the WAL recovery path
// itself uses the natural-key [Graph.DelEdgePropertyByHandle] because its
// endpoints are codec-decoded natural keys at replay time. It is a no-op when
// the relationship does not carry key, and refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of srcID towards
// dstID carries handle (handle 0 included).
//
// DelEdgePropertyByHandleID is safe for concurrent use.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such token can exist,
// and the WAL-backed store refuses the same call. The error return is a
// breaking change: DelEdgePropertyByHandleID used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on srcID's adjacency entry. The
// refusal is retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) DelEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandleID(ctx, w, srcID, dstID, handle); err != nil {
			return err
		}
		return w.RemoveRelProperty(ctx, handle, key)
	})

}
