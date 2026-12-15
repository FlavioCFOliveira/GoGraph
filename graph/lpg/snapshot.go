package lpg

// BeginRead opens a snapshot of the newest committed state. Release it with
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
