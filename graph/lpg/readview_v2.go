package lpg

// readview_v2.go — *Graph as a [graph.GraphV2] (rmp #3432, sprint 382
// decision D2b).
//
// The fallible contract is added BESIDE the existing read surface (decision
// D16a): no existing method changes, so every current caller keeps compiling
// and behaving the same. This engine reads RAM only, so its reads cannot fail;
// the one error it reports is [graph.ErrViewClosed], for a read through a view
// after [graph.View.Close]. The store-backed engine implements the same
// interfaces over the store/kernel cursors, where reads do fail.
//
// Every answer is the LIVE topology at one instant, the rule the snapshot CSR
// build applies ([csr.BuildFromAdjListAsOf] with [ReadView.LiveNodeFilter]): a
// node counts when it exists at the instant, an edge when it is visible at the
// instant and both endpoints exist.

import (
	"iter"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// *Graph implements the fallible graph contract.
var _ graph.GraphV2[string, float64] = (*Graph[string, float64])(nil)

// liveScanChunk is how many node ids a counting scan copies out of the mapper
// per [graph.Mapper.AppendIDs] call. It bounds the scan's buffer, and no mapper
// lock is held while the copied ids are resolved.
const liveScanChunk = 1024

// Order returns the number of nodes that exist at the newest committed state.
// It implements [graph.GraphV2]; the error is always nil.
//
// O(1) when no node creation or removal is pending reclamation, otherwise one
// pass over the interned ids.
//
// Safe for concurrent use.
func (g *Graph[N, W]) Order() (uint64, error) {
	s := g.BeginRead()
	defer g.EndRead(s)
	return g.liveOrderAt(s), nil
}

// Size returns the number of edges at the newest committed state whose two
// endpoints exist; parallel edges count separately. It implements
// [graph.GraphV2]; the error is always nil.
//
// O(V + E) unless versioning is disarmed and no node is tombstoned, in which
// case it is O(1).
//
// Safe for concurrent use.
func (g *Graph[N, W]) Size() (uint64, error) {
	s := g.BeginRead()
	defer g.EndRead(s)
	return g.liveSizeAt(s), nil
}

// HasEdge reports whether an edge from src to dst exists at the newest
// committed state with both endpoints existing. It returns false when either
// endpoint is unknown. It implements [graph.GraphV2]; the error is always nil.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasEdge(src, dst N) (bool, error) {
	s := g.BeginRead()
	defer g.EndRead(s)
	return g.liveHasEdgeAt(src, dst, s), nil
}

// View opens a [graph.View] pinned at the newest committed state, through
// [Graph.BeginRead]. The caller must call Close on it; until then the view
// holds back the reclamation of every version it can read. It implements
// [graph.GraphV2]; the error is always nil.
//
// The returned view is safe for concurrent use by several goroutines for every
// method except Close, which must not run concurrently with any other method
// of the same view.
//
// Safe for concurrent use.
func (g *Graph[N, W]) View() (graph.View[N, W], error) {
	return &fallibleView[N, W]{g: g, snap: g.BeginRead()}, nil
}

// liveOrderAt is [Graph.Order] at s.
func (g *Graph[N, W]) liveOrderAt(s *Snapshot) uint64 {
	// The stored live count is exact for s whenever every retained birth and
	// death record is visible to s; see [ReadView.LiveNodeCountExact].
	if g.LiveCountExactAsOf(s) {
		return g.LiveOrderStored()
	}
	var n uint64
	g.scanLiveAt(s, func(graph.NodeID) { n++ })
	return n
}

// liveSizeAt is [Graph.Size] at s.
func (g *Graph[N, W]) liveSizeAt(s *Snapshot) uint64 {
	if s == nil && g.LiveNodeFilterStored() == nil {
		// Disarmed and no tombstone: the stored state is the only state and
		// every interned node is live, so the adjacency's counter is exact.
		return g.adj.Size()
	}
	var n uint64
	g.scanLiveAt(s, func(id graph.NodeID) {
		for _, nb := range g.EntryViewAsOf(id, s).Neighbours {
			if g.NodeExistsAsOf(nb, s) {
				n++
			}
		}
	})
	return n
}

// liveHasEdgeAt is [Graph.HasEdge] at s.
func (g *Graph[N, W]) liveHasEdgeAt(src, dst N, s *Snapshot) bool {
	m := g.adj.Mapper()
	srcID, ok := m.Lookup(src)
	if !ok {
		return false
	}
	dstID, ok := m.Lookup(dst)
	if !ok {
		return false
	}
	if !g.NodeExistsAsOf(srcID, s) || !g.NodeExistsAsOf(dstID, s) {
		return false
	}
	return g.HasEdgeByIDAsOf(srcID, dstID, s)
}

// scanLiveAt calls visit for every interned node id that exists at s, in
// [graph.Mapper.Walk] order. No mapper lock is held while visit runs.
func (g *Graph[N, W]) scanLiveAt(s *Snapshot, visit func(graph.NodeID)) {
	m := g.adj.Mapper()
	ids := make([]graph.NodeID, 0, liveScanChunk)
	var cur graph.MapperCursor
	for !cur.Done() {
		ids, cur = m.AppendIDs(ids[:0], cur, liveScanChunk)
		for _, id := range ids {
			if g.NodeExistsAsOf(id, s) {
				visit(id)
			}
		}
	}
}

// fallibleView is the [graph.View] that [Graph.View] returns: a graph bound to
// one snapshot it owns and releases on Close.
//
// Safe for concurrent use by several goroutines for every method except Close,
// which must not run concurrently with any other method of the same view.
type fallibleView[N comparable, W any] struct {
	g    *Graph[N, W]
	snap *Snapshot

	// closed is set once by Close; every read checks it first.
	closed atomic.Bool
	// err is the first error that stopped an iterator; nil until one has.
	err atomic.Pointer[error]
}

// Order implements [graph.View].
func (v *fallibleView[N, W]) Order() (uint64, error) {
	if v.closed.Load() {
		return 0, graph.ErrViewClosed
	}
	return v.g.liveOrderAt(v.snap), nil
}

// Size implements [graph.View].
func (v *fallibleView[N, W]) Size() (uint64, error) {
	if v.closed.Load() {
		return 0, graph.ErrViewClosed
	}
	return v.g.liveSizeAt(v.snap), nil
}

// HasEdge implements [graph.View].
func (v *fallibleView[N, W]) HasEdge(src, dst N) (bool, error) {
	if v.closed.Load() {
		return false, graph.ErrViewClosed
	}
	return v.g.liveHasEdgeAt(src, dst, v.snap), nil
}

// Neighbours implements [graph.View]. It yields the out-neighbours of n in
// adjacency slot order, skipping a neighbour that does not exist at the view's
// instant or whose key the mapper can no longer resolve. On a weightless graph
// every weight is the zero W.
func (v *fallibleView[N, W]) Neighbours(n N) iter.Seq2[N, W] {
	return func(yield func(N, W) bool) {
		if v.closed.Load() {
			v.fail(graph.ErrViewClosed)
			return
		}
		g, s := v.g, v.snap
		m := g.adj.Mapper()
		id, ok := m.Lookup(n)
		if !ok || !g.NodeExistsAsOf(id, s) {
			return
		}
		e := g.EntryViewAsOf(id, s)
		var zero W
		for i, nb := range e.Neighbours {
			if !g.NodeExistsAsOf(nb, s) {
				continue
			}
			key, ok := m.Resolve(nb)
			if !ok {
				continue
			}
			w := zero
			if i < len(e.Weights) {
				w = e.Weights[i]
			}
			if !yield(key, w) {
				return
			}
		}
	}
}

// Err implements [graph.View].
func (v *fallibleView[N, W]) Err() error {
	if p := v.err.Load(); p != nil {
		return *p
	}
	return nil
}

// Close implements [graph.View]: it releases the snapshot exactly once.
func (v *fallibleView[N, W]) Close() {
	if v.closed.CompareAndSwap(false, true) {
		v.g.EndRead(v.snap)
	}
}

// fail records err as the view's error unless one is already recorded.
func (v *fallibleView[N, W]) fail(err error) {
	v.err.CompareAndSwap(nil, &err)
}
