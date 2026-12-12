package lpg

// readview_v2.go — *Graph as a [graph.GraphV2] (rmp #3432, sprint 382
// decision D2b).
//
// The fallible contract is added BESIDE the existing read surface (decision
// D16a): no existing method changes, so every current caller keeps compiling
// and behaving the same. This engine reads RAM only, so its reads cannot fail;
// the errors it reports are [graph.ErrViewClosed], for a read through a view
// after [graph.View.Close], and ctx's error: every read checks ctx when it
// starts, and every node or neighbour scan checks it once per
// [liveScanChunk] items, so a cancelled O(V + E) count stops promptly. The store-backed engine implements the same
// interfaces over the store/kernel cursors, where reads do fail.
//
// Every answer is the LIVE topology at one instant, the rule the snapshot CSR
// build applies ([csr.BuildFromAdjListAsOf] with [ReadView.LiveNodeFilter]): a
// node counts when it exists at the instant, an edge when it is visible at the
// instant and both endpoints exist.

import (
	"context"
	"iter"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// *Graph implements the fallible graph contract.
var _ graph.GraphV2[string, float64] = (*Graph[string, float64])(nil)

// liveScanChunk is how many node ids a counting scan copies out of the mapper
// per [graph.Mapper.AppendIDs] call. It bounds the scan's buffer, no mapper
// lock is held while the copied ids are resolved, and it is the interval, in
// nodes or neighbours, between two checks of the caller's ctx.
const liveScanChunk = 1024

// Order returns the number of nodes that exist at the newest committed state.
// It implements [graph.GraphV2]; the only error is ctx's.
//
// O(1) when no node creation or removal is pending reclamation, otherwise one
// pass over the interned ids.
//
// Safe for concurrent use.
func (g *Graph[N, W]) Order(ctx context.Context) (uint64, error) {
	if g.backend != nil {
		return g.backend.Order(ctx)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	return g.liveOrderAt(ctx, s)
}

// Size returns the number of edges at the newest committed state whose two
// endpoints exist; parallel edges count separately. It implements
// [graph.GraphV2]; the only error is ctx's.
//
// O(V + E) unless versioning is disarmed and no node is tombstoned, in which
// case it is O(1).
//
// Safe for concurrent use.
func (g *Graph[N, W]) Size(ctx context.Context) (uint64, error) {
	if g.backend != nil {
		return g.backend.Size(ctx)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	return g.liveSizeAt(ctx, s)
}

// HasEdge reports whether an edge from src to dst exists at the newest
// committed state with both endpoints existing. It returns false when either
// endpoint is unknown. It implements [graph.GraphV2]; the only error is ctx's.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasEdge(ctx context.Context, src, dst N) (bool, error) {
	if g.backend != nil {
		return g.backend.HasEdge(ctx, src, dst)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	return g.liveHasEdgeAt(src, dst, s), nil
}

// View opens a [graph.View] pinned at the newest committed state, through
// [Graph.BeginRead]. The caller must call Close on it; until then the view
// holds back the reclamation of every version it can read. It implements
// [graph.GraphV2]; the only error is ctx's, checked before the view opens.
//
// The returned view is safe for concurrent use by several goroutines for every
// method except Close, which must not run concurrently with any other method
// of the same view.
//
// Safe for concurrent use.
func (g *Graph[N, W]) View(ctx context.Context) (graph.View[N, W], error) {
	if g.backend != nil {
		return g.backend.View(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &fallibleView[N, W]{g: g, snap: g.BeginRead()}, nil
}

// liveOrderAt is [Graph.Order] at s; its only error is ctx's.
func (g *Graph[N, W]) liveOrderAt(ctx context.Context, s *Snapshot) (uint64, error) {
	// The stored live count is exact for s whenever every retained birth and
	// death record is visible to s; see [ReadView.LiveNodeCountExact].
	if g.LiveCountExactAsOf(s) {
		return g.LiveOrderStored(), nil
	}
	var n uint64
	err := g.scanLiveAt(ctx, s, func(graph.NodeID) error {
		n++
		return nil
	})
	return n, err
}

// liveSizeAt is [Graph.Size] at s; its only error is ctx's.
func (g *Graph[N, W]) liveSizeAt(ctx context.Context, s *Snapshot) (uint64, error) {
	if s == nil && g.LiveNodeFilterStored() == nil {
		// Disarmed and no tombstone: the stored state is the only state and
		// every interned node is live, so the adjacency's counter is exact.
		return g.adj.Size(), nil
	}
	var n uint64
	err := g.scanLiveAt(ctx, s, func(id graph.NodeID) error {
		for i, nb := range g.EntryViewAsOf(id, s).Neighbours {
			if i%liveScanChunk == liveScanChunk-1 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if g.NodeExistsAsOf(nb, s) {
				n++
			}
		}
		return nil
	})
	return n, err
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
// [graph.Mapper.Walk] order, and stops at the first error visit returns or at
// ctx's error, checked once per chunk of [liveScanChunk] ids. No mapper lock
// is held while visit runs.
func (g *Graph[N, W]) scanLiveAt(ctx context.Context, s *Snapshot, visit func(graph.NodeID) error) error {
	m := g.adj.Mapper()
	ids := make([]graph.NodeID, 0, liveScanChunk)
	var cur graph.MapperCursor
	for !cur.Done() {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids, cur = m.AppendIDs(ids[:0], cur, liveScanChunk)
		for _, id := range ids {
			if g.NodeExistsAsOf(id, s) {
				if err := visit(id); err != nil {
					return err
				}
			}
		}
	}
	return nil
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
func (v *fallibleView[N, W]) Order(ctx context.Context) (uint64, error) {
	if v.closed.Load() {
		return 0, graph.ErrViewClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return v.g.liveOrderAt(ctx, v.snap)
}

// Size implements [graph.View].
func (v *fallibleView[N, W]) Size(ctx context.Context) (uint64, error) {
	if v.closed.Load() {
		return 0, graph.ErrViewClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return v.g.liveSizeAt(ctx, v.snap)
}

// HasEdge implements [graph.View].
func (v *fallibleView[N, W]) HasEdge(ctx context.Context, src, dst N) (bool, error) {
	if v.closed.Load() {
		return false, graph.ErrViewClosed
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return v.g.liveHasEdgeAt(src, dst, v.snap), nil
}

// Neighbours implements [graph.View]. It yields the out-neighbours of n in
// adjacency slot order, skipping a neighbour that does not exist at the view's
// instant or whose key the mapper can no longer resolve. On a weightless graph
// every weight is the zero W. ctx is checked when the iteration starts and
// once per [liveScanChunk] neighbours; its error stops the iteration and is
// recorded for [fallibleView.Err].
func (v *fallibleView[N, W]) Neighbours(ctx context.Context, n N) iter.Seq2[N, W] {
	return func(yield func(N, W) bool) {
		if v.closed.Load() {
			v.fail(graph.ErrViewClosed)
			return
		}
		if err := ctx.Err(); err != nil {
			v.fail(err)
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
			if i%liveScanChunk == liveScanChunk-1 {
				if err := ctx.Err(); err != nil {
					v.fail(err)
					return
				}
			}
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
