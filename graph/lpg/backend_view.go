package lpg

// ReadAtBackendView returns a view of g bound to snap that reads the storage
// backend through pv — a backend view the caller holds and whose lifetime
// covers the returned view's — instead of the view [Backend.PagedView] would
// build for snap. [ReadView.Paged] returns pv. snap describes the instant for
// the callers that read it (a snapshot built by [NewBackendSnapshot]).
//
// The returned view is safe for concurrent use when pv is. A nil pv reads through
// the backend at snap ([BackendData.ReadData]).
func (g *Graph[N, W]) ReadAtBackendView(snap *Snapshot, pv any) *ReadView[N, W] {
	return &ReadView[N, W]{g: g, snap: snap, paged: pv}
}
