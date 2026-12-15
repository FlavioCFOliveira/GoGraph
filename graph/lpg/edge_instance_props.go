package lpg

// SetEdgePropertyAt records the property `key`=`value` for the directed
// edge instance (src, dst) at the supplied 1-based CREATE index. Returns
// any error returned by the installed [SchemaValidator]; when the validator
// rejects the write the graph state is left unchanged.
//
// SetEdgePropertyAt is safe for concurrent use.//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-ordinal properties. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrBackendUnsupported] and changes nothing: the store has no CREATE
// ordinals (D565).
func (g *Graph[N, W]) SetEdgePropertyAt(_, _ N, _ int64, _ string, _ PropertyValue) error {

	return unsupportedAt("SetEdgePropertyAt")

}

// EdgePropertiesAt returns the property map recorded at instance `idx`
// of the directed edge (src, dst). Returns nil when the instance was
// never written or when either endpoint is unknown.
//
// This per-instance store is guarded by its own per-shard mutex and is
// only per-operation atomic: it is NOT cross-store consistent with
// [Graph.EdgeCreateCount], [Graph.EdgeLabelsAt], or the adjacency layer
// outside a transaction barrier. A reader correlating the count of
// populated instance indices with [Graph.EdgeCreateCount] while a
// multi-CREATE multigraph transaction commits can observe a partial
// cross-store state (count ahead of the populated indices). To read a
// consistent cross-store view, take a snapshot with [Graph.BeginRead] and
// resolve every correlated read through the [ReadView] that [Graph.ReadAt]
// returns, releasing it with [Graph.EndRead]. (This used to say "bracket the
// correlated reads in Graph.View"; that method was removed by rmp #2344 — see
// rmp #2379.) Writers must share ONE transaction record for their writes to land
// at one instant; see [Graph.ApplyAtomically]. Also see docs/isolation-design.md.
//
// EdgePropertiesAt is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesAt(_, _ N, _ int64) map[string]PropertyValue {

	return nil

}

// EdgePropertiesAtAsOf is [Graph.EdgePropertiesAt] as the instance stood at
// snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesAtAsOf(_, _ N, _ int64, _ *Snapshot) map[string]PropertyValue {

	return nil

}
