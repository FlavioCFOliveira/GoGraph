package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// AddEdgeHIfAbsent adds a relationship from src to dst with weight w unless one
// with handle already exists on the pair:
//
//   - handle 0 creates the endpoints when missing and an untyped relationship,
//     as [Graph.AddEdgeH] does, and reports true;
//   - a handle the pair already has is a no-op that reports false;
//   - any other handle is refused with an error wrapping
//     [ErrBackendUnsupported]: the store assigns relationship ids, so a caller
//     cannot choose one.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error; it reports false with any error.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) AddEdgeHIfAbsent(src, dst N, w W, handle uint64) (inserted bool, err error) {

	wt := w
	err = g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
		inserted, err = bwAddEdgeHIfAbsent(ctx, w, src, dst, wt, handle)
		return err
	})
	return inserted && err == nil, err

}

// EdgeLabelsByHandleID is [Graph.EdgeLabelsByHandle] for endpoints given by id.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil (see the
// package documentation).
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgeLabelsByHandleID(srcID, dstID graph.NodeID, handle uint64) []string {

	rel, _, found := g.bRel(nil, nil, srcID, dstID, handle, false)
	return relLabels(rel, found)

}

// EdgeLabelsByHandleIDAsOf is [Graph.EdgeLabelsByHandleID] at snap. A nil snap
// reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgeLabelsByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) []string {

	rel, _, found := g.bRel(snap, nil, srcID, dstID, handle, false)
	return relLabels(rel, found)

}

// EdgePropertiesByHandleID is [Graph.EdgePropertiesByHandle] for endpoints
// given by id.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil (see the
// package documentation).
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertiesByHandleID(srcID, dstID graph.NodeID, handle uint64) map[string]PropertyValue {

	_, props, _ := g.bRel(nil, nil, srcID, dstID, handle, true)
	return props

}

// EdgePropertiesByHandleIDAsOf is [Graph.EdgePropertiesByHandleID] at snap. A
// nil snap reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertiesByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) map[string]PropertyValue {

	_, props, _ := g.bRel(snap, nil, srcID, dstID, handle, true)
	return props

}

// EdgePropertyByHandleIDAsOf returns property key of the relationship from
// srcID to dstID with handle at snap, and whether it is set: false when handle
// is 0, the pair has no relationship with handle, or the relationship has no
// such property. A nil snap reads the newest committed state. It returns the
// value [Graph.EdgePropertiesByHandleIDAsOf] holds under key.
//
// Safe for concurrent use. It is lossy: a storage failure reads as not set (see
// the package documentation).
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertyByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, key string, snap *Snapshot) (PropertyValue, bool) {

	_, props, _ := g.bRel(snap, nil, srcID, dstID, handle, true)
	v, ok := props[key]
	return v, ok

}

// SetEdgeLabelByHandleID is [Graph.SetEdgeLabelByHandle] for endpoints given by
// id: it refuses with an error wrapping [ErrRelTypeImmutable] when the
// relationship has a type other than name, and is a no-op otherwise. It refuses
// with an error wrapping [ErrEdgeHandleNotFound], changing nothing, when no
// relationship from srcID to dstID has handle (handle 0 included).
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. SetEdgeLabelByHandleID is safe for concurrent
// use.
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) SetEdgeLabelByHandleID(srcID, dstID graph.NodeID, handle uint64, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		rel, err := bwHandleID(ctx, w, srcID, dstID, handle)
		if err != nil {
			return err
		}
		return bwSetRelLabel(rel, true, name)
	})

}

// SetEdgePropertyByHandleID is [Graph.SetEdgePropertyByHandle] for endpoints
// given by id. It refuses with an error wrapping [ErrEdgeHandleNotFound],
// changing nothing, when no relationship from srcID to dstID has handle (handle
// 0 included). The installed [SchemaValidator] runs before anything is written,
// and its refusal is returned. A property key longer than [MaxTokenLen] bytes
// is refused with an error wrapping [ErrTokenTooLong], and nothing is written.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. SetEdgePropertyByHandleID is safe for
// concurrent use.
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) SetEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandleID(ctx, w, srcID, dstID, handle); err != nil {
			return err
		}
		return w.SetRelProperty(ctx, handle, key, value)
	})

}

// DelEdgePropertyByHandleID is [Graph.DelEdgePropertyByHandle] for endpoints
// given by id: it removes property key from the relationship from srcID to
// dstID with handle, and is a no-op when the relationship has no such property.
// It refuses with an error wrapping [ErrEdgeHandleNotFound], changing nothing,
// when no relationship from srcID to dstID has handle (handle 0 included).
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. DelEdgePropertyByHandleID is safe for
// concurrent use.
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) DelEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandleID(ctx, w, srcID, dstID, handle); err != nil {
			return err
		}
		return w.RemoveRelProperty(ctx, handle, key)
	})

}
