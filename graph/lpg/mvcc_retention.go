package lpg

// MarkRevocable opts the reader of s in to revocation by the engine's
// retention budget; the snapshot's owner calls it before s is shared. A nil
// s is ignored. Safe for concurrent use.
func (g *Graph[N, W]) MarkRevocable(s *Snapshot) {
	if s == nil {
		return
	}
	if br, ok := g.backend.(BackendRevocation); ok {
		br.MarkRevocable(s)
	}
}

// CheckSnapshot returns an error matching mvcc.ErrSnapshotTooOld when the
// reader of s has been revoked, and nil otherwise; a nil result proves every
// read made through s before the call was exact. Safe for concurrent use.
func (g *Graph[N, W]) CheckSnapshot(s *Snapshot) error {
	if s == nil {
		return nil
	}
	if br, ok := g.backend.(BackendRevocation); ok {
		return br.CheckSnapshot(s)
	}
	return nil
}

// BeginReadRevocable is [Graph.BeginRead] for a reader that accepts revocation:
// when the retained versions exceed the retention budget
// ([Graph.SetMVCCRetentionBudget]) and this reader is the oldest, the vacuum
// revokes it, and versions it needed may then be freed.
//
// # The caller MUST validate after reading
//
// Reads through a revoked snapshot are not exact: an accessor may return state
// committed after the snapshot's instant. Call [Graph.CheckSnapshot] AFTER the
// reads whose results are used; a nil result proves every read made before the
// call was exact, and [ErrSnapshotTooOld] means the results must be discarded.
// A reader that cannot validate must use [Graph.BeginRead], which is never
// revoked.
//
// The result is released with [Graph.EndRead]. It returns nil when versioning is
// disarmed, exactly as BeginRead does.
//
// Safe for concurrent use.
func (g *Graph[N, W]) BeginReadRevocable() *Snapshot {
	s := g.BeginRead()
	g.MarkRevocable(s)
	return s
}
