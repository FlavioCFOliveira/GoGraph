package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SetNodeProperty sets property key of the node keyed n to value, creating the
// node when it is absent. The installed [SchemaValidator] runs before anything
// is written, and its refusal is returned. A property key longer than
// [MaxTokenLen] bytes is refused with an error wrapping [ErrTokenTooLong], and
// nothing is written.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) SetNodeProperty(n N, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeProperty(ctx, w, n, key, value)
	})

}

// GetNodeProperty returns property key of the node keyed n at the newest
// committed state, and whether it is set. A transaction reads its own writes
// through [Graph.WriterViewOf].
//
// It is lossy: a storage failure reads as not set (see the package
// documentation). [Graph.NodePropertyCtx] returns the failure.
func (g *Graph[N, W]) GetNodeProperty(n N, key string) (PropertyValue, bool) {

	return g.bProp(nil, nil, n, key)

}

// DelNodeProperty removes property key from the node keyed n; it is a no-op
// when the node is absent or has no such property.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error.
func (g *Graph[N, W]) DelNodeProperty(n N, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelNodeProperty(ctx, w, n, key)
	})

}

// NodeProperties returns the properties of the node keyed n at the newest
// committed state, as a map the caller owns; nil when it has none or is absent.
// A transaction reads its own writes through [Graph.WriterViewOf].
//
// It is lossy: a storage failure reads as nil (see the package documentation).
// [Graph.NodePropertiesCtx] returns the failure.
func (g *Graph[N, W]) NodeProperties(n N) map[string]PropertyValue {

	return g.bProps(nil, nil, n)

}

// NodePropertiesByID is [Graph.NodeProperties] for a node given by id, for
// callers that already hold the id (the Cypher result-materialisation path).
//
// It is lossy: a storage failure reads as nil (see the package documentation).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertiesByID(id graph.NodeID) map[string]PropertyValue {

	return g.bPropsByID(nil, nil, id)

}

// NodePropertiesByIDFunc calls visit once for each property of the node id at
// the newest committed state, in unspecified order; zero times for a node with
// no properties or an absent node. The properties are read before visit runs,
// so visit may call any method of g.
//
// It is lossy: a storage failure visits nothing (see the package
// documentation).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertiesByIDFunc(id graph.NodeID, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bPropsByID(nil, nil, id), visit)

}

// NodePropertiesByIDFuncAsOf is [Graph.NodePropertiesByIDFunc] at snap. A nil
// snap reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure visits nothing.
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertiesByIDFuncAsOf(id graph.NodeID, snap *Snapshot, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bPropsByID(snap, nil, id), visit)

}

// NodePropertyByID returns property key of the node id at the newest committed
// state, and whether it is set: false for a node without the property and for
// an absent node, the missing-key-is-null semantics of openCypher property
// access. It backs the Cypher scalar-projection path, which reads one property
// of a bound node.
//
// It is lossy: a storage failure reads as not set (see the package
// documentation).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertyByID(id graph.NodeID, key string) (PropertyValue, bool) {

	return g.bPropByID(nil, nil, id, key)

}
