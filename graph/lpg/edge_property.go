package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SetEdgeProperty sets property key to value on every relationship from src to
// dst; it is a no-op when there is none. The installed [SchemaValidator] runs
// before anything is written, and its refusal is returned. A property key
// longer than [MaxTokenLen] bytes is refused with an error wrapping
// [ErrTokenTooLong], and nothing is written.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. [Graph.SetEdgePropertyByHandle] writes one
// relationship only.
func (g *Graph[N, W]) SetEdgeProperty(src, dst N, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetEdgeProperty(ctx, w, src, dst, key, value)
	})

}

// GetEdgeProperty returns property key of the directed edge (src, dst) at the
// newest committed state, and whether it is set. When several relationships
// connect the pair, the result is the union of their properties, a later
// relationship in traversal order winning a key. A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// Which of them is the later one is fixed within a snapshot, and is not the order of their
// creation: v0.19.0 gave the value of the newest one. Where the values can differ, read one
// relationship with [Graph.EdgePropertyByHandle].
//
// It is lossy: a storage failure reads as not set (see the package
// documentation). [Graph.EdgePropertyCtx] returns the failure.
func (g *Graph[N, W]) GetEdgeProperty(src, dst N, key string) (PropertyValue, bool) {

	v, ok := g.bEdgeProps(nil, nil, src, dst)[key]
	return v, ok

}

// GetEdgePropertyAsOf is [Graph.GetEdgeProperty] at snap. A nil snap reads the
// newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as not set.
func (g *Graph[N, W]) GetEdgePropertyAsOf(src, dst N, key string, snap *Snapshot) (PropertyValue, bool) {

	v, ok := g.bEdgeProps(snap, nil, src, dst)[key]
	return v, ok

}

// EdgeHasProperty reports whether the directed edge (src, dst) has property key
// at the newest committed state. When several relationships connect the pair,
// the result is the union of their properties, a later relationship in
// traversal order winning a key.
//
// It is lossy: a storage failure reads as false (see the package
// documentation).
func (g *Graph[N, W]) EdgeHasProperty(src, dst N, key string) bool {

	_, ok := g.bEdgeProps(nil, nil, src, dst)[key]
	return ok

}

// EdgeHasPropertyAsOf is [Graph.EdgeHasProperty] at snap. A nil snap reads the
// newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as false.
func (g *Graph[N, W]) EdgeHasPropertyAsOf(src, dst N, key string, snap *Snapshot) bool {

	_, ok := g.bEdgeProps(snap, nil, src, dst)[key]
	return ok

}

// DelEdgeProperty removes property key from every relationship from src to dst;
// it is a no-op when there is none or none has the property.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) DelEdgeProperty(src, dst N, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelEdgeProperty(ctx, w, src, dst, key)
	})

}

// EdgeProperties returns the properties of the directed edge (src, dst) at the
// newest committed state; nil when it has none or does not exist. When several
// relationships connect the pair, the result is the union of their properties,
// a later relationship in traversal order winning a key: see
// [Graph.GetEdgeProperty] for that order. A transaction reads
// its own writes through [Graph.WriterViewOf].
//
// It is lossy: a storage failure reads as nil (see the package documentation).
// [Graph.EdgePropertiesCtx] returns the failure.
func (g *Graph[N, W]) EdgeProperties(src, dst N) map[string]PropertyValue {

	return g.bEdgeProps(nil, nil, src, dst)

}

// EdgePropertiesAsOf is [Graph.EdgeProperties] at snap. A nil snap reads the
// newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
func (g *Graph[N, W]) EdgePropertiesAsOf(src, dst N, snap *Snapshot) map[string]PropertyValue {

	return g.bEdgeProps(snap, nil, src, dst)

}

// EdgePropertiesByID is [Graph.EdgeProperties] for endpoints given by id, for
// callers that already hold both ids.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) EdgePropertiesByID(srcID, dstID graph.NodeID) map[string]PropertyValue {

	return g.bEdgePropsByID(nil, nil, srcID, dstID)

}

// EdgePropertiesByIDAsOf is [Graph.EdgePropertiesByID] at snap. A nil snap
// reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) EdgePropertiesByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot) map[string]PropertyValue {

	return g.bEdgePropsByID(snap, nil, srcID, dstID)

}

// ForEachEdgeProperty calls visit once for each property of the directed edge
// (src, dst) that [Graph.EdgeProperties] returns, in unspecified order; zero
// times when either endpoint is absent or the pair has no properties. The
// properties are read before visit runs, so visit may call any method of g.
//
// It is lossy: a storage failure visits nothing (see the package
// documentation).
func (g *Graph[N, W]) ForEachEdgeProperty(src, dst N, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgeProps(nil, nil, src, dst), visit)

}

// ForEachEdgePropertyAsOf is [Graph.ForEachEdgeProperty] at snap. A nil snap
// reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing.
func (g *Graph[N, W]) ForEachEdgePropertyAsOf(src, dst N, snap *Snapshot, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgeProps(snap, nil, src, dst), visit)

}

// ForEachEdgePropertyByID is [Graph.ForEachEdgeProperty] for endpoints given by
// id: visit is called once per property of [Graph.EdgePropertiesByID]'s result.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing.
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) ForEachEdgePropertyByID(srcID, dstID graph.NodeID, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgePropsByID(nil, nil, srcID, dstID), visit)

}

// ForEachEdgePropertyByIDAsOf is [Graph.ForEachEdgePropertyByID] at snap. A nil
// snap reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing.
//
// The ids are valid only while their nodes exist: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) ForEachEdgePropertyByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bEdgePropsByID(snap, nil, srcID, dstID), visit)

}
