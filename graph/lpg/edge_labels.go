package lpg

import "github.com/FlavioCFOliveira/GoGraph/graph"

// EdgeLabels returns the distinct non-empty types of the relationships from src
// to dst at the newest committed state, in first-seen traversal order; nil when
// either endpoint is absent or no relationship of the pair has a type. A
// transaction reads its own writes through [Graph.WriterViewOf].
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil (see the
// package documentation).
func (g *Graph[N, W]) EdgeLabels(src, dst N) []string {

	return g.bEdgeLabels(nil, nil, src, dst)

}

// EdgeLabelsAsOf is [Graph.EdgeLabels] at s. A nil s reads the newest committed
// state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
func (g *Graph[N, W]) EdgeLabelsAsOf(src, dst N, s *Snapshot) []string {

	return g.bEdgeLabels(s, nil, src, dst)

}

// EdgeLabelsByID is [Graph.EdgeLabels] for endpoints given by id, for callers
// that already hold both ids.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil (see the
// package documentation).
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) EdgeLabelsByID(srcID, dstID graph.NodeID) []string {

	return g.bEdgeLabelsByID(nil, nil, srcID, dstID)

}

// EdgeLabelsByIDAsOf is [Graph.EdgeLabelsByID] at snap. A nil snap reads the
// newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) EdgeLabelsByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot) []string {

	return g.bEdgeLabelsByID(snap, nil, srcID, dstID)

}

// ForEachEdgeLabelByID calls visit once for each type [Graph.EdgeLabelsByID]
// returns, in the same order. The types are read before visit runs, so visit
// may call any method of g.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing (see
// the package documentation).
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) ForEachEdgeLabelByID(srcID, dstID graph.NodeID, visit func(name string)) {

	bVisitLabels(g.bEdgeLabelsByID(nil, nil, srcID, dstID), visit)

}

// ForEachEdgeLabelByIDAsOf is [Graph.ForEachEdgeLabelByID] at snap. A nil snap
// reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing.
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) ForEachEdgeLabelByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot, visit func(name string)) {

	bVisitLabels(g.bEdgeLabelsByID(snap, nil, srcID, dstID), visit)

}
