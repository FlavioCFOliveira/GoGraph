package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SetEdgeProperty records the named property on the directed edge
// (src, dst). The edge must already exist; otherwise the call is a
// no-op (mirroring SetEdgeLabel). Returns any error returned by the
// installed [SchemaValidator]; when the validator rejects the write the
// graph state is left unchanged.
//
// The value is written into the per-slot columnar block of src at every slot
// whose neighbour is dst, so the per-pair view coalesces to the latest value
// for the key. The write is copy-on-write under the adjacency shard lock: a new
// immutable column block is built with every dst-matching slot updated and is
// published with a single atomic store, so a concurrent lock-free reader
// observes either the prior block or the fully-updated one.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src's adjacency entry. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgeProperty(src, dst N, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeProperty(ctx, w, src, dst, key, value)
	})

}

// GetEdgeProperty returns the property value attached to the
// directed edge (src, dst) under key. When several parallel edges connect the
// pair it returns the value of the HIGHEST adjacency slot towards dst that
// carries key — the most recently created relationship that has it.
//
// Each parallel relationship owns the cells of its own slot (rmp #3137): a
// by-handle write ([Graph.SetEdgePropertyByHandle], and every Cypher write)
// changes one relationship only, so parallel relationships may carry different
// values and the per-pair answer is the highest slot's, not the value written
// last. A [Graph.SetEdgeProperty] writes every slot of the pair, so after it the
// pair reads back the value it wrote, and every parallel relationship reports
// it through the by-handle read as well.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) GetEdgeProperty(src, dst N, key string) (PropertyValue, bool) {

	v, ok := g.bEdgeProps(nil, nil, src, dst)[key]
	return v, ok

}

// GetEdgePropertyAsOf is [Graph.GetEdgeProperty] as the edge stood at snap. A
// nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) GetEdgePropertyAsOf(src, dst N, key string, snap *Snapshot) (PropertyValue, bool) {

	v, ok := g.bEdgeProps(snap, nil, src, dst)[key]
	return v, ok

}

// EdgeHasProperty reports whether the directed edge (src, dst) carries a value
// under key that would materialise to a NON-NULL Cypher value — without
// building that value. It is the storage-presence fast path behind a bound
// relationship's `r.key IS NOT NULL` / `IS NULL` predicate: the caller needs
// only the boolean presence, so fetching and boxing the value (as
// [Graph.GetEdgeProperty] / [Graph.EdgeProperties] would) is pure waste.
//
// Congruence with the value path is BY CONSTRUCTION, on two axes:
//
//   - Per-pair coalescing — it folds parallel edges exactly as
//     [Graph.EdgeProperties] does: the LATEST dst-matching adjacency slot that
//     carries key wins. The returned answer therefore reflects the same single
//     coalesced value the Cypher evaluator would observe via EdgeProperties,
//     never an earlier shadowed write.
//   - Kind gating — the winning slot's storage kind is tested with
//     [kindMapsToNonNullCypher], which mirrors cypher.lpgPropToExpr's
//     nullability table. A present-but-null-mapping property (a stored PropTime
//     or PropBytes) reads as Null through Cypher, so this reports false for it,
//     exactly as `r.key IS NOT NULL` would evaluate to false.
//
// The scan reads only validity bits and per-column kind tags (no value cell), so
// it allocates nothing. Returns false when either endpoint or key is unknown, or
// when no dst-matching slot carries a non-null-mapping value for key.
//
// Concurrency-safe under the same lock-free contract as [Graph.GetEdgeProperty]:
// it reads an immutable published columnar block and bounds its scan by the
// shorter of the block and the neighbours snapshot, so a concurrent copy-on-write
// writer is observed atomically (old block or new, never half-built).
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeHasProperty(src, dst N, key string) bool {

	_, ok := g.bEdgeProps(nil, nil, src, dst)[key]
	return ok

}

// EdgeHasPropertyAsOf is [Graph.EdgeHasProperty] as the edge stood at snap. A
// nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeHasPropertyAsOf(src, dst N, key string, snap *Snapshot) bool {

	_, ok := g.bEdgeProps(snap, nil, src, dst)[key]
	return ok

}

// DelEdgeProperty removes the named property from the directed edge
// (src, dst). No-op if absent. The key is cleared on every dst-matching slot so
// the per-pair view no longer reports it.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such token can exist,
// and the WAL-backed store refuses the same call. The error return is a
// breaking change: DelEdgeProperty used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src's adjacency entry. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) DelEdgeProperty(src, dst N, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelEdgeProperty(ctx, w, src, dst, key)
	})

}

// EdgeProperties returns a snapshot of every property currently
// attached to the directed edge (src, dst). When several parallel edges connect
// the pair the result is the latest-wins coalesced union across their slots.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeProperties(src, dst N) map[string]PropertyValue {

	return g.bEdgeProps(nil, nil, src, dst)

}

// EdgePropertiesAsOf is [Graph.EdgeProperties] as the edge stood at snap.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesAsOf(src, dst N, snap *Snapshot) map[string]PropertyValue {

	return g.bEdgeProps(snap, nil, src, dst)

}

// EdgePropertiesByID is the NodeID-keyed counterpart of [Graph.EdgeProperties]:
// it returns the latest-wins coalesced property map of the directed edge
// identified by the endpoint NodeIDs (srcID, dstID), or nil when the pair
// carries no properties. It is the edge dual of [Graph.NodePropertiesByID].
//
// Unlike [Graph.EdgeProperties] it performs NO Mapper access — no external-key →
// NodeID lookup — so a caller that already holds both endpoint NodeIDs can
// resolve edge properties without re-entering the Mapper. This is precisely what
// the snapshot collectors require: they enumerate endpoints from inside
// [graph.Mapper.Walk], which holds a Mapper shard read lock across its callback,
// and the Mapper contract forbids re-entry there while a writer may be running
// (graph/mapper.go:337-345, #1648). The read is served from the lock-free
// immutable adjacency entry, so EdgePropertiesByID is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByID(srcID, dstID graph.NodeID) map[string]PropertyValue {

	return g.bEdgePropsByID(nil, nil, srcID, dstID)

}

// EdgePropertiesByIDAsOf is [Graph.EdgePropertiesByID] as the edge stood at
// snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot) map[string]PropertyValue {

	return g.bEdgePropsByID(snap, nil, srcID, dstID)

}

// ForEachEdgeProperty streams the latest-wins coalesced property set of the
// directed edge (src, dst), invoking visit once per emitted (name, value)
// without building the intermediate per-pair map that [Graph.EdgeProperties]
// returns. It is the allocation-fusing counterpart of [Graph.EdgeProperties],
// the edge analogue of [Graph.NodePropertiesByIDFunc]: a caller that re-keys
// every property into a different map (chiefly the Cypher result path, which
// converts each lpg.PropertyValue into a cypher/expr value) would otherwise
// allocate a throwaway map[string]PropertyValue only to range over it once.
// Streaming the values lets the caller build its target map directly, removing
// that intermediate allocation per relationship row.
//
// visit is called zero times when either endpoint is unknown or the pair carries
// no properties. See [Graph.ForEachEdgePropertyByID] for the coalescing and
// concurrency contract.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachEdgeProperty(src, dst N, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgeProps(nil, nil, src, dst), visit)

}

// ForEachEdgePropertyAsOf is [Graph.ForEachEdgeProperty] as the edge stood at
// snap.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachEdgePropertyAsOf(src, dst N, snap *Snapshot, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgeProps(snap, nil, src, dst), visit)

}

// ForEachEdgePropertyByID is the NodeID-keyed counterpart of
// [Graph.ForEachEdgeProperty] and the streaming counterpart of
// [Graph.EdgePropertiesByID]: it invokes visit once per (name, value) of the
// latest-wins coalesced property set of the edge identified by the endpoint
// NodeIDs (srcID, dstID), without materialising the intermediate map.
//
// Like [Graph.EdgePropertiesByID] it performs NO Mapper access, so a caller that
// already holds both endpoint NodeIDs avoids re-entering the Mapper.
//
// Coalescing: the per-pair view folds parallel edges by taking the LATEST
// dst-matching adjacency slot per key. Because the columns are per-slot and a key
// is present in at most one column per slot, visit fires at most once per name
// PER SLOT; across the parallel slots a name MAY be visited more than once, so a
// consumer that needs the single coalesced value MUST apply last-write-wins (the
// last emission for a name is the coalesced winner, exactly as
// [Graph.EdgePropertiesByID] records out[name] = v). A map-building consumer gets
// this for free.
//
// Concurrency-safe under the same lock-free contract as
// [Graph.EdgePropertiesByID]: it reads an immutable, atomically-published
// columnar block and neighbours snapshot and bounds the scan by the shorter of
// the two, so a concurrent copy-on-write writer is observed atomically (old
// snapshot or new, never half-built). Unlike [Graph.NodePropertiesByIDFunc] NO
// lock is held across visit — the reads are lock-free atomic-pointer loads — so
// visit imposes no re-entrancy restriction. The PropertyValue passed to visit is
// a value copy of the immutable cell, so copying it out (or deriving an
// independent value from it) is safe; for the boxed Bytes/List kinds the same
// slice-aliasing caveat as [Graph.GetEdgeProperty] applies.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachEdgePropertyByID(srcID, dstID graph.NodeID, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgePropsByID(nil, nil, srcID, dstID), visit)

}

// ForEachEdgePropertyByIDAsOf is [Graph.ForEachEdgePropertyByID] as the edge
// stood at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// It resolves the neighbours and the columnar block from ONE entry, so the two
// are the same version. The previous form loaded them separately and bounded
// the scan by the shorter length, which kept the index in range but did not
// make the columns agree — adequate under the barrier, not under a snapshot.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachEdgePropertyByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgePropsByID(snap, nil, srcID, dstID), visit)

}
