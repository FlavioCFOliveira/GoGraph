package lpg

// backend.go — the storage-backend hook of Graph (sprint 382 task 3434,
// user decision on FINDING 4828).
//
// # Why a hook
//
// The paged engine's record, index, kernel and transaction packages import
// this package (for PropertyValue and its kinds), so this package cannot
// import them: the store-backed graph lives in graph/lpg/paged, which imports
// both. Code that holds a *Graph — the Cypher engine, store.Open's callers,
// the examples — reaches it through this hook. A Graph built by [New] has no
// backend and behaves exactly as before (D16a); a Graph built by the paged
// package carries one, and the methods below route to it.
//
// # What routes
//
// [Graph.BeginRead] and [Graph.EndRead] (the snapshot lifecycle), [Graph.ReadAt]
// (the view a snapshot is read through, which then exposes the backend's view
// through [ReadView.Paged]), the graph.GraphV2 surface (Order, Size, HasEdge,
// View, AddNode, AddEdge, RemoveEdge), [Graph.SharedMemoryBudget] and
// [Graph.CloseCtx]. A backend that also implements [BackendData] receives the
// label, property and edge mutators, the batch brackets and the label and
// property readers (backend_data.go, D563–D565). The rest of Graph's surface
// reads and writes the in-memory engine, which on a backed graph is an empty
// skeleton that ported callers do not use.

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// ErrBackendAttached is returned by [Graph.AttachBackend] when the graph
// already carries a backend.
var ErrBackendAttached = errors.New("lpg: graph already has a storage backend")

// Backend is a storage engine behind a [Graph] (the paged engine of
// graph/lpg/paged). It serves the fallible graph contract and the snapshot
// lifecycle of the graph it is attached to.
//
// Implementations are safe for concurrent use by any number of goroutines.
type Backend[N comparable, W any] interface {
	graph.GraphV2[N, W]

	// BeginRead opens a read snapshot at the newest committed state and
	// registers it with the backend's reclamation horizon. The result is
	// built with [NewBackendSnapshot] and released with EndRead.
	BeginRead() *Snapshot
	// EndRead releases a snapshot BeginRead returned; nil is ignored.
	EndRead(s *Snapshot)
	// PagedView returns the backend's read view bound to s — a value that
	// implements the Cypher paged read seam — or nil for a nil s: a view of
	// the newest committed state would read without a registered snapshot,
	// which the backend's reclamation may overtake. For a snapshot its
	// BeginRead opened it returns the same view at every call, so the read
	// failures recorded through it and the snapshot's revocation are seen by
	// every reader of s.
	PagedView(s *Snapshot) any
	// SharedMemoryBudget returns the backend's one memory budget (D17a), or
	// nil.
	SharedMemoryBudget() *memtrack.Budget
	// Close releases the backend: it stops its goroutines and closes its
	// files. It is idempotent.
	Close(ctx context.Context) error
}

// BackendRevocation is the optional capability of a storage [Backend] whose
// read snapshots can be revoked by its own retention budget: [Graph.MarkRevocable]
// and [Graph.CheckSnapshot] route to it for the snapshots its BeginRead
// opened, instead of to the in-memory engine's horizon, which a backend
// snapshot is not registered in.
//
// Implementations are safe for concurrent use.
type BackendRevocation interface {
	// MarkRevocable opts the reader of s in to revocation; it is called by
	// the snapshot's owner before s is shared.
	MarkRevocable(s *Snapshot)
	// CheckSnapshot returns an error matching [ErrSnapshotTooOld] when the
	// reader of s has been revoked, and nil otherwise; a nil result proves
	// every read made through s before the call was exact.
	CheckSnapshot(s *Snapshot) error
}

// AttachBackend makes b the storage backend of g. It must be called once,
// before g is shared with another goroutine; it fails with
// [ErrBackendAttached] when g already has one. It is meant for
// graph/lpg/paged, which builds the graph it attaches to.
func (g *Graph[N, W]) AttachBackend(b Backend[N, W]) error {
	if b == nil {
		return errors.New("lpg: nil storage backend")
	}
	if g.backend != nil {
		return ErrBackendAttached
	}
	g.backend = b
	if d, ok := b.(BackendData[N, W]); ok {
		g.bdata = d
	}
	return nil
}

// Backend returns g's storage backend, or nil for an in-memory graph built by
// [New]. Safe for concurrent use.
func (g *Graph[N, W]) Backend() Backend[N, W] { return g.backend }

// Paged returns what the backend's [Backend.PagedView] returns for a nil
// snapshot — nil, since a view needs a registered snapshot — and nil for a
// graph without a backend. A reader that needs a view opens a snapshot and
// uses [ReadView.Paged]. Safe for concurrent use.
func (g *Graph[N, W]) Paged() any {
	if g.backend == nil {
		return nil
	}
	return g.backend.PagedView(nil)
}

// SharedMemoryBudget returns the backend's memory budget, or nil for a graph
// without a backend. Safe for concurrent use.
func (g *Graph[N, W]) SharedMemoryBudget() *memtrack.Budget {
	if g.backend == nil {
		return nil
	}
	return g.backend.SharedMemoryBudget()
}

// NewBackendSnapshot returns a snapshot of a storage backend: startTS is the
// instant it reads at, txID the reading transaction (0 for none) and state
// the backend's own snapshot state, returned by [Snapshot.BackendState]. The
// result is released through the backend, never through the in-memory
// engine's horizon.
func NewBackendSnapshot(startTS, txID uint64, state any) *Snapshot {
	return &Snapshot{startTS: startTS, txID: txID, backend: state}
}

// BackendState returns the backend state of a snapshot built by
// [NewBackendSnapshot], or nil for any other snapshot (and for nil).
func (s *Snapshot) BackendState() any {
	if s == nil {
		return nil
	}
	return s.backend
}

// Paged returns the backend's read view this view reads through (see
// [Backend.PagedView]), or nil when the graph has no backend.
func (v *ReadView[N, W]) Paged() any { return v.paged }
