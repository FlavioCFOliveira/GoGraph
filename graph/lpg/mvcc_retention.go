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

// BeginReadRevocable is [Graph.BeginRead] for a reader that accepts revocation
// ([Graph.MarkRevocable]): when the engine's undo retention budget is exceeded,
// the engine may revoke it, and the history it needed may then be purged.
//
// Reads through a revoked snapshot are not exact. Call [Graph.CheckSnapshot]
// after the reads whose results are used: a nil result proves every read made
// before the call was exact, and an error matching mvcc.ErrSnapshotTooOld means
// the results must be discarded. A reader that cannot validate uses
// [Graph.BeginRead], whose snapshot is not revocable.
//
// The result is released with [Graph.EndRead]. Safe for concurrent use.
func (g *Graph[N, W]) BeginReadRevocable() *Snapshot {
	s := g.BeginRead()
	g.MarkRevocable(s)
	return s
}
