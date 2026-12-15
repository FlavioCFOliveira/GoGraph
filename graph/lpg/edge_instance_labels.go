package lpg

// SetEdgeLabelAt attaches `name` to the directed edge instance
// (src, dst) at the supplied 1-based CREATE index. No-op when either
// endpoint is unknown to the underlying mapper.
//
// SetEdgeLabelAt is safe for concurrent use.//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgeLabelAt used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-ordinal types. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrBackendUnsupported] and changes nothing: the store has no CREATE
// ordinals (D565).
func (g *Graph[N, W]) SetEdgeLabelAt(_, _ N, _ int64, _ string) error {

	return unsupportedAt("SetEdgeLabelAt")

}

// EdgeLabelsAt returns the labels recorded at instance `idx` of the
// directed edge (src, dst). Returns nil when the instance was never
// labelled, when either endpoint is unknown, or when no per-instance
// store has been initialised for this pair.
//
// This per-instance store is guarded by its own per-shard mutex and is
// only per-operation atomic: it is NOT cross-store consistent with
// [Graph.EdgeCreateCount], [Graph.EdgePropertiesAt], or the adjacency
// layer outside a transaction barrier. A reader correlating this with
// [Graph.EdgeCreateCount] while a multi-CREATE multigraph transaction
// commits can observe a partial cross-store state. To read a consistent
// cross-store view, take a snapshot with [Graph.BeginRead] and resolve every
// correlated read through the [ReadView] that [Graph.ReadAt] returns, releasing
// it with [Graph.EndRead]. (This used to say "bracket the correlated reads in
// Graph.View"; that method was removed by rmp #2344 and the advice was left
// pointing at it — see rmp #2379.) Writers must share ONE transaction record for
// their writes to land at one instant; see [Graph.ApplyAtomically]. Also see
// docs/isolation-design.md.
//
// EdgeLabelsAt is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsAt(_, _ N, _ int64) []string {

	return nil

}

// EdgeLabelsAtAsOf is [Graph.EdgeLabelsAt] as the instance stood at snap. A nil
// snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsAtAsOf(_, _ N, _ int64, _ *Snapshot) []string {

	return nil

}

// RemoveEdgeInstance discards every per-instance label and property
// for (src, dst) at `idx` so subsequent reads (EdgeLabelsAt /
// EdgePropertiesAt) return empty. Used by DELETE to drop a specific
// logical edge while leaving sibling instances at other indices
// untouched.
//
// RemoveEdgeInstance is safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-ordinal records. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// The error return is a breaking change: RemoveEdgeInstance used to return
// nothing.
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrBackendUnsupported] and changes nothing: the store has no CREATE
// ordinals (D565).
func (g *Graph[N, W]) RemoveEdgeInstance(_, _ N, _ int64) error {

	return unsupportedAt("RemoveEdgeInstance")

}
