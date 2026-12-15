package lpg

import "github.com/FlavioCFOliveira/GoGraph/graph"

// EdgeLabels returns the names of every label attached to the
// directed edge (src, dst) in unspecified order. The returned slice
// is freshly allocated and may be mutated by the caller. If either
// endpoint is unknown or the endpoint pair has no labels attached,
// EdgeLabels returns nil.
//
// EdgeLabels is the dual of [Graph.NodeLabels]. It is safe for
// concurrent use; the snapshot is taken under the per-shard RWMutex
// (one of 16 stripes keyed by the src endpoint) and the registry's
// own lock.
//
// The returned set is DERIVED: the union of the relationship type stored
// inline in each dst-matching adjacency slot and the per-shard overflow store
// (the second-and-later types of a multi-label pair and any orphaned types).
// Distinct labels are deduplicated across both sources, so a multigraph pair
// whose parallel slots happen to share a type reports it once.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabels(src, dst N) []string {

	return g.bEdgeLabels(nil, nil, src, dst)

}

// EdgeLabelsAsOf is [Graph.EdgeLabels] as the edge stood at s. A nil snapshot
// reads the current value, which is what a writer inside the barrier needs; see
// snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsAsOf(src, dst N, s *Snapshot) []string {

	return g.bEdgeLabels(s, nil, src, dst)

}

// EdgeLabelsByID is the NodeID-keyed counterpart of [Graph.EdgeLabels]: it
// returns the labels attached to the directed edge identified by the endpoint
// NodeIDs (srcID, dstID), in unspecified order, or nil when the pair carries no
// labels. It is the edge dual of [Graph.NodeLabelsByID].
//
// Unlike [Graph.EdgeLabels] it performs NO Mapper access — no external-key →
// NodeID lookup — so a caller that already holds both endpoint NodeIDs can
// resolve edge labels without re-entering the Mapper. This is precisely what the
// snapshot collectors require: they enumerate endpoints from inside
// [graph.Mapper.Walk], which holds a Mapper shard read lock across its callback,
// and the Mapper contract forbids re-entry there while a writer may be running
// (graph/mapper.go:337-345, #1648). The label snapshot is still taken under the
// per-shard edge-label RWMutex and the registry's own lock, so EdgeLabelsByID is
// safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByID(srcID, dstID graph.NodeID) []string {

	return g.bEdgeLabelsByID(nil, nil, srcID, dstID)

}

// EdgeLabelsByIDAsOf is [Graph.EdgeLabelsByID] as the edge stood at s.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot) []string {

	return g.bEdgeLabelsByID(snap, nil, srcID, dstID)

}

// ForEachEdgeLabelByID streams the distinct labels of the directed edge (src,
// dst), invoking visit once per resolved label name without materialising the
// []string that [Graph.EdgeLabelsByID] returns. It is the allocation-fusing
// counterpart of EdgeLabelsByID — the edge-label analogue of
// [Graph.ForEachNodeLabelByID] — chiefly for the snapshot writer.
//
// The distinct label ids (inline slots + overflow, deduplicated) are gathered
// under the edge-label shard read lock; names are resolved and visited after the
// lock is released, exactly as EdgeLabelsByID does, so visit may safely read the
// graph. The dedup scratch is the same small per-call slice EdgeLabelsByID uses;
// the saving is the []string result slice the caller would otherwise range over.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachEdgeLabelByID(srcID, dstID graph.NodeID, visit func(name string)) {

	bVisitLabels(g.bEdgeLabelsByID(nil, nil, srcID, dstID), visit)

}

// ForEachEdgeLabelByIDAsOf is [Graph.ForEachEdgeLabelByID] as the edge stood at
// snap.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachEdgeLabelByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot, visit func(name string)) {

	bVisitLabels(g.bEdgeLabelsByID(snap, nil, srcID, dstID), visit)

}
