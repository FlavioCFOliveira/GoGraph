package lpg

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// NodeLabelsByIDAsOf returns the names of every label id carried at s, in
// unspecified order, or nil when it carried none.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodeLabelsByIDAsOf(id graph.NodeID, s *Snapshot) []string {

	return g.bLabelsByID(s, nil, id)

}

// NodeLabelsAsOf is [Graph.NodeLabelsByIDAsOf] keyed by the external node key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsAsOf(n N, s *Snapshot) []string {

	return g.bLabels(s, nil, n)

}

// HasNodeLabelByIDAsOf reports whether id carried the named label at s.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) HasNodeLabelByIDAsOf(id graph.NodeID, name string, s *Snapshot) bool {

	return slices.Contains(g.bLabelsByID(s, nil, id), name)

}

// HasNodeLabelAsOf is [Graph.HasNodeLabelByIDAsOf] keyed by the external node
// key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabelAsOf(n N, name string, s *Snapshot) bool {

	return slices.Contains(g.bLabels(s, nil, n), name)

}

// NodePropertiesByIDAsOf returns a map of every property id carried at s, or
// nil when it carried none.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertiesByIDAsOf(id graph.NodeID, s *Snapshot) map[string]PropertyValue {

	return g.bPropsByID(s, nil, id)

}

// NodePropertiesAsOf is [Graph.NodePropertiesByIDAsOf] keyed by the external
// node key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertiesAsOf(n N, s *Snapshot) map[string]PropertyValue {

	return g.bProps(s, nil, n)

}

// NodePropertyByIDAsOf returns the value id carried under key at s.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertyByIDAsOf(id graph.NodeID, key string, s *Snapshot) (PropertyValue, bool) {

	return g.bPropByID(s, nil, id, key)

}

// NodePropertyScalarByIDAsOf is [Graph.NodePropertyByIDAsOf] without boxing: it
// returns the value id carried under key at s as a [PropertyScalar], so an
// int64, float64, bool or string read allocates nothing on the current-version
// path. A PropTime, PropBytes or PropList value is reported by kind only; read
// it with [Graph.NodePropertyByIDAsOf]. ok is false when the property is absent.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertyScalarByIDAsOf(id graph.NodeID, key string, s *Snapshot) (PropertyScalar, bool) {

	pv, ok := g.bPropByID(s, nil, id, key)
	if !ok {
		return PropertyScalar{}, false
	}
	return ScalarOf(pv), true

}

// NodePropertyScalarsByIDAsOf reads several properties of id at s in one call
// (rmp #3336): out[i] and present[i] are exactly what
// [Graph.NodePropertyScalarByIDAsOf] returns for keys[i] at s. out and present
// must be at least as long as keys.
//
// It takes the node's property-shard read lock and looks the node up once for
// all the keys, instead of once per key, and decodes a wide bag's header once.
// The keys are read under that one lock, so the answers are also mutually
// consistent when s is nil. It allocates nothing for up to eight keys.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
//
// An id is valid only while its node exists: see [Graph.NodeLabelsByID].
func (g *Graph[N, W]) NodePropertyScalarsByIDAsOf(id graph.NodeID, keys []string, s *Snapshot, out []PropertyScalar, present []bool) {

	g.bScalars(s, nil, id, keys, out, present)

}

// GetNodePropertyAsOf is [Graph.NodePropertyByIDAsOf] keyed by the external
// node key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) GetNodePropertyAsOf(n N, key string, s *Snapshot) (PropertyValue, bool) {

	return g.bProp(s, nil, n, key)

}
