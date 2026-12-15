package lpg

// NodeLabelsInUse returns the distinct names of every label currently
// attached to at least one non-tombstoned node, in unspecified order.
// Labels borne only by tombstoned (removed) nodes are excluded.
//
// The returned slice is freshly allocated and non-nil; when no live node
// carries a label it is empty (len 0). The caller owns the slice and may
// mutate it.
//
// NodeLabelsInUse is safe for concurrent use. It snapshots each of the 16
// node-label shards under that shard's RLock (one at a time) and resolves
// ids through the lock-free [LabelRegistry]. The result is a point-in-time
// view and is not guaranteed to be consistent across shards.
//
// It is a STORED-state primitive: it reflects every uncommitted write, because
// it is an eagerly maintained structure with no versioned form. It is not one
// of the committed-only present-state readers (rmp #2965, round 6); see
// docs/design-write-conflict-detection.md.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsInUse() []string {

	return g.bInUse(false)

}

// PropertyKeysInUse returns the distinct names of every property key
// present on at least one non-tombstoned node, or on at least one edge
// whose endpoints are both non-tombstoned, in unspecified order. The
// result is the union across the node and edge property stores.
//
// The returned slice is freshly allocated and non-nil; when no live
// element carries a property it is empty (len 0). The caller owns the
// slice and may mutate it.
//
// PropertyKeysInUse is safe for concurrent use. It snapshots each of the
// 16 node-property shards and each of the 16 edge-property shards under
// that shard's RLock (one at a time) and resolves ids through the
// lock-free [PropertyKeyRegistry]. The result is a point-in-time view and
// is not guaranteed to be consistent across shards.
//
// It is a STORED-state primitive: it reflects every uncommitted write, because
// it is an eagerly maintained structure with no versioned form. It is not one
// of the committed-only present-state readers (rmp #2965, round 6); see
// docs/design-write-conflict-detection.md.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) PropertyKeysInUse() []string {

	return g.bInUse(true)

}
