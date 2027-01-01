package lpg

// BeginRead opens a snapshot of the newest committed state. It holds every commit that was
// acknowledged to anybody before the call, because no commit is acknowledged before it is visible
// (rmp #4148). Release it with
// [Graph.EndRead] exactly once, on every path: an unreleased snapshot holds
// the engine's reclamation horizon. Safe for concurrent use.
func (g *Graph[N, W]) BeginRead() *Snapshot { return g.backend.BeginRead() }

// EndRead releases a snapshot [Graph.BeginRead] returned; nil is ignored.
// Safe for concurrent use.
func (g *Graph[N, W]) EndRead(s *Snapshot) {
	if s == nil {
		return
	}
	g.backend.EndRead(s)
}

// LastAcknowledged returns the instant of the newest commit that was acknowledged to anybody, or of
// the newest one the open found; 0 for a backend that does not say. Every snapshot begun afterwards
// holds that commit. Safe for concurrent use.
func (g *Graph[N, W]) LastAcknowledged() uint64 {
	if b, ok := g.backend.(interface{ LastAcknowledged() uint64 }); ok {
		return b.LastAcknowledged()
	}
	return 0
}
