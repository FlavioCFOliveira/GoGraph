package lpg

// ReadView is the graph bound to one snapshot: every read through it answers
// as of that instant. Obtain one from [Graph.ReadAt] (or
// [Graph.WriterViewOf] inside a write transaction); the zero value is not
// usable.
//
// A view is immutable and safe for concurrent use, on the same terms as the
// backend view it reads through ([ReadView.Paged]).
//
// An id or a handle read through a view is valid in every read through that view. One kept
// from an earlier view can name another node or relationship: see [Graph.NodeLabelsByID] and
// [Graph.SetEdgePropertyByHandle].
type ReadView[N comparable, W any] struct {
	g    *Graph[N, W]
	snap *Snapshot
	// paged is the storage backend's view bound to snap ([Backend.PagedView]).
	paged any
}

// ReadAt binds g to snap, returning a view whose every read is resolved at
// that instant. A nil snapshot yields a view of the newest committed state,
// read without a registered snapshot.
func (g *Graph[N, W]) ReadAt(snap *Snapshot) *ReadView[N, W] {
	return &ReadView[N, W]{g: g, snap: snap, paged: g.backend.PagedView(snap)}
}

// Raw returns the underlying graph, unbound.
func (v *ReadView[N, W]) Raw() *Graph[N, W] { return v.g }

// Snapshot returns the instant this view reads at, or nil for a view of the
// newest committed state.
func (v *ReadView[N, W]) Snapshot() *Snapshot { return v.snap }

// At returns a view of the same graph bound to a different snapshot.
func (v *ReadView[N, W]) At(snap *Snapshot) *ReadView[N, W] { return v.g.ReadAt(snap) }

// Paged returns the backend's read view this view reads through (see
// [Backend.PagedView]); nil for a view of a nil snapshot.
func (v *ReadView[N, W]) Paged() any { return v.paged }

// WriteView is the graph's write surface bound to one write transaction
// ([Graph.Writer]): every mutator writes inside that storage transaction, or
// as one implicit storage transaction over the zero [WriteTx] (D565).
//
// Each write is stored whole or not at all. One that fails before it changed
// anything leaves the transaction usable; one that fails half-way dooms it: the
// transaction can only be rolled back, and its end returns the error of that write
// even when the caller ignored it ([WriteTx.Err]).
//
// It is valid only while its transaction is open and must not be retained
// past it. Two goroutines must not drive one write transaction concurrently.
type WriteView[N comparable, W any] struct {
	g *Graph[N, W]
	b *backendWriteTx
}

// Graph returns the graph this view writes to.
func (wv WriteView[N, W]) Graph() *Graph[N, W] { return wv.g }

// Read returns the graph as this view's transaction reads it, its own writes
// included ([Graph.WriterViewOf]).
func (wv WriteView[N, W]) Read() *ReadView[N, W] { return wv.g.WriterViewOf(wv.Tx()) }

// WriteTx names one open write transaction: what [Graph.ApplyVersioned] hands
// its closure and [Graph.BeginVersionedTx] returns. The zero value names no
// transaction: a write through it runs as one implicit transaction and a read
// sees the newest committed state.
//
// It is valid only while its transaction is open and must not be retained
// past it.
type WriteTx struct {
	// b is the storage transaction; nil for the zero value.
	b *backendWriteTx
}
