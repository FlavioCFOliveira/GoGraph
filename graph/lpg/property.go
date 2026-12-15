package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SetNodeProperty records the named property on n with the given
// value, inserting n into the graph if necessary. Returns the error
// from the underlying [adjlist.AdjList.AddNode] when present, any
// error returned by the installed [SchemaValidator], or [ErrIndexedRawWrite].
//
// Index maintenance: SetNodeProperty writes the graph directly and delivers no
// change to the secondary indexes, which only the engine's write path maintains
// (see [ErrIndexedRawWrite]). While any index is registered on, or being built
// for, [Graph.IndexManager] it is therefore refused with [ErrIndexedRawWrite]
// and changes nothing — a value written here would be invisible to an index
// seek. Write an indexed graph through the engine, or seed the graph through
// this method BEFORE its first index is created: creating an index backfills it
// from the graph.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's properties or existence. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetNodeProperty(n N, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwSetNodeProperty(ctx, w, n, key, value)
	})

}

// GetNodeProperty returns the property value attached to n under
// key, and a bool reporting whether the property is set.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) GetNodeProperty(n N, key string) (PropertyValue, bool) {

	return g.bProp(nil, nil, n, key)

}

// DelNodeProperty removes the named property from n. No-op if absent.
//
// Index maintenance: DelNodeProperty delivers no change to the secondary
// indexes, which only the engine's write path maintains, so a value it removed
// stayed reachable through an index seek. While any index is registered on, or
// being built for, [Graph.IndexManager] it is refused with [ErrIndexedRawWrite]
// and changes nothing.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such token can exist,
// and the WAL-backed store refuses the same call.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's properties or existence. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) DelNodeProperty(n N, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		return bwDelNodeProperty(ctx, w, n, key)
	})

}

// NodeProperties returns a snapshot of every property currently
// attached to n.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeProperties(n N) map[string]PropertyValue {

	return g.bProps(nil, nil, n)

}

// NodePropertiesByID is the NodeID-keyed counterpart of [Graph.NodeProperties].
// It skips the external-key → NodeID Mapper lookup, so callers that already
// hold the NodeID — chiefly the Cypher result-materialisation path, which
// resolves the NodeID once for identity and then needs both properties and
// labels — avoid a redundant Mapper round-trip per node. The returned map is a
// fresh copy owned by the caller; it is nil when id has no recorded
// properties. Concurrency-safe under the same contract as NodeProperties.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertiesByID(id graph.NodeID) map[string]PropertyValue {

	return g.bPropsByID(nil, nil, id)

}

// NodePropertiesByIDFunc invokes visit once per property attached to the node
// identified by id, passing the resolved property name and a value copy of the
// PropertyValue. It is the allocation-fusing counterpart of
// [Graph.NodePropertiesByID]: callers that immediately re-key every property
// into a different map (chiefly the Cypher result-materialisation path, which
// converts each lpg.PropertyValue into a cypher/expr value) would otherwise
// allocate a throwaway intermediate map[string]PropertyValue only to range over
// it once. Streaming the bag through visit lets the caller build its target map
// directly, removing that intermediate allocation per returned node.
//
// visit is called zero times for a node with no recorded properties (and for an
// unknown id). The iteration order is unspecified, matching Go map iteration.
//
// Concurrency and isolation: visit runs while the property shard's read lock is
// held, so it observes a consistent snapshot of the node's properties relative
// to any concurrent writer holding the shard write lock — identical to the
// guarantee of [Graph.NodePropertiesByID]. visit therefore MUST NOT call back
// into any Graph method that takes a property-shard lock (it would deadlock) and
// MUST NOT retain the PropertyValue beyond the callback in a way that aliases
// graph-internal state; the PropertyValue passed in is a value copy, so copying
// it out (or deriving an independent value from it) is safe and is the intended
// use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertiesByIDFunc(id graph.NodeID, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bPropsByID(nil, nil, id), visit)

}

// NodePropertiesByIDFuncAsOf is [Graph.NodePropertiesByIDFunc] as the node
// stood at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertiesByIDFuncAsOf(id graph.NodeID, snap *Snapshot, visit func(name string, pv PropertyValue)) {

	bVisitProps(g.bPropsByID(snap, nil, id), visit)

}

// NodePropertyByID returns the single property keyed by name attached to the
// node identified by id, without materialising the node's full property map. It
// is the single-key counterpart of [Graph.NodePropertiesByID] and exists for
// the Cypher scalar-projection fast path: a predicate or projection that reads
// only n.name from a bound node fetches just that one value instead of copying
// every property into a fresh map per row.
//
// The boolean reports whether the property is present (false for both an
// unknown key name and a node that carries no such property), mirroring the
// missing-key-is-null semantics of openCypher property access. The returned
// PropertyValue is a value copy owned by the caller. Concurrency-safe under the
// same contract as [Graph.NodeProperties]: the read holds the property shard's
// read lock for the duration of the lookup, so it observes a consistent view of
// the node's properties relative to any concurrent writer holding the shard
// write lock.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertyByID(id graph.NodeID, key string) (PropertyValue, bool) {

	return g.bPropByID(nil, nil, id, key)

}
