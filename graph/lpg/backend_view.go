package lpg

// backend_view.go — a read view over a backend view the caller already holds
// (sprint 382 task 3450).
//
// [Graph.ReadAt] asks the backend for the view of a snapshot it opened
// ([Backend.PagedView]). A write transaction of the paged engine owns its own
// view instead — its snapshot, its txid and its current statement write
// sequence — which no snapshot handed to ReadAt can name. The Cypher write
// surface binds the statement's operators to that view through
// [Graph.ReadAtBackendView].

// ReadAtBackendView returns a view of g bound to snap that reads the storage
// backend through pv — a backend view the caller holds and whose lifetime
// covers the returned view's — instead of the view [Backend.PagedView] would
// build for snap. [ReadView.Paged] returns pv. snap describes the instant for
// the callers that read it (a snapshot built by [NewBackendSnapshot]); the
// in-memory engine is never read through it.
//
// The returned view is safe for concurrent use when pv is. A nil pv yields a
// view of the in-memory engine at snap, exactly as [Graph.ReadAt] on a graph
// without a backend.
func (g *Graph[N, W]) ReadAtBackendView(snap *Snapshot, pv any) *ReadView[N, W] {
	return &ReadView[N, W]{g: g, snap: snap, paged: pv}
}
