package search

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrNoPath is returned by point-to-point search algorithms when no
// path exists between the requested endpoints.
var ErrNoPath = errors.New("search: no path between endpoints")

// AStar computes a shortest path from src to dst on c, guided by the
// caller-supplied heuristic h. h must be admissible (h(n) is a lower
// bound on the true cost from n to dst) for optimality; if h is also
// consistent (h(u) <= w(u,v) + h(v) for every edge u->v) the search
// never re-expands a node. Admissibility and consistency are caller
// contracts; AStar does not validate them.
//
// Returns the path from src to dst (inclusive) with the corresponding
// total cost, or [ErrNoPath] when dst is unreachable. Returns
// [ErrNegativeWeight] if any edge weight in c is strictly negative.
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns [ErrInvalidInput] otherwise; integer
// Weight types skip that pass. For floating-point Weight types it also
// validates that h never returns NaN or ±Inf at each push; a poisoned
// heuristic returns [ErrInvalidInput] rather than a spurious [ErrNoPath].
//
// Integer-Weight overflow precondition. The priority-queue key is the
// f-score f = g + h, accumulated in W's own arithmetic with no overflow
// guard on the hot path (mirroring [Dijkstra]'s cumulative-distance
// precondition). For an integer Weight type the caller must ensure that
// maxEdgeWeight·diameter + maxHeuristic fits W; otherwise f wraps and the
// heap mis-orders exploration. Note the returned cost is dist[dst] — the
// true g-value, tracked separately from the f-score key — so it remains
// correct even if an f-score wraps; only the exploration order (hence
// which equal-cost alternative is settled) is affected. The NaN/±Inf gate
// above covers only floating-point W.
//
// For hot loops, prefer the zero-allocation primitive [AStarInto].
func AStar[W Weight](
	c *csr.CSR[W],
	src, dst graph.NodeID,
	h func(graph.NodeID) W,
) ([]graph.NodeID, W, error) {
	defer metrics.Time("search.AStar").Stop()
	path, cost, err := AStarCtx(context.Background(), c, src, dst, h)
	if err != nil {
		metrics.IncCounter("search.AStar.errors", 1)
	}
	return path, cost, err
}

// AStarCtx is the context-aware variant of [AStar]. ctx.Err() is
// checked every 4096 heap pops; on cancellation returns
// (nil, zero, wrapped ctx.Err()). For floating-point Weight types it
// also validates that h never returns NaN or ±Inf at each push; a
// poisoned heuristic returns [ErrInvalidInput] rather than a spurious
// [ErrNoPath].
func AStarCtx[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src, dst graph.NodeID,
	h func(graph.NodeID) W,
) ([]graph.NodeID, W, error) {
	defer metrics.Time("search.AStarCtx").Stop()
	var zero W
	maxID := uint64(c.MaxNodeID())
	st := acquireDijkstra[W](maxID)
	defer releaseDijkstra(st)

	var path []graph.NodeID
	cost, err := aStarCore[W](ctx, c, src, dst, h, st.dist[:maxID], st.parent[:maxID], st.found[:maxID], &st.heap, &path)
	if err != nil {
		metrics.IncCounter("search.AStarCtx.errors", 1)
		return nil, zero, err
	}
	return path, cost, nil
}

// AStarInto is the zero-allocation primitive behind [AStar]. The
// caller provides the dist, parent, and found scratch slices (each
// at least c.MaxNodeID()) and a path destination slice that is
// truncated and appended to. The returned cost matches [AStar].
//
// If any scratch slice is too small, [ErrBufferTooSmall] is returned.
//
// Concurrency: the caller's buffers are written in-place; concurrent
// callers must supply separate buffers.
func AStarInto[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src, dst graph.NodeID,
	h func(graph.NodeID) W,
	dist []W,
	parent []graph.NodeID,
	found []bool,
	path *[]graph.NodeID,
) (W, error) {
	defer metrics.Time("search.AStarInto").Stop()
	var zero W
	maxID := uint64(c.MaxNodeID())
	if uint64(len(dist)) < maxID || uint64(len(parent)) < maxID || uint64(len(found)) < maxID {
		metrics.IncCounter("search.AStarInto.errors", 1)
		return zero, ErrBufferTooSmall
	}
	heap := acquireDijkHeap[W](maxID)
	defer releaseDijkHeap(heap)
	cost, err := aStarCore[W](ctx, c, src, dst, h, dist[:maxID], parent[:maxID], found[:maxID], heap, path)
	if err != nil {
		metrics.IncCounter("search.AStarInto.errors", 1)
	}
	return cost, err
}

// aStarCore is the shared algorithm body. Pre-conditions:
//   - len(dist), len(parent), len(found) all equal c.MaxNodeID();
//   - heap has been reset to empty;
//   - *path may be non-nil; it is truncated to 0 length before use
//     and its underlying array is reused if cap permits.
//
// canonical A*: NaN/Inf gate + precondition checks + heap loop + reconstruction
func aStarCore[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src, dst graph.NodeID,
	h func(graph.NodeID) W,
	dist []W,
	parent []graph.NodeID,
	found []bool,
	heap *dijkHeap[W],
	path *[]graph.NodeID,
) (W, error) {
	var zero W
	weights := c.WeightsSlice()
	// Float Weight types: NaN / +/-Inf silently breaks f-score
	// comparisons. Fail fast; integer W short-circuits in O(1).
	if anyFloatInvalid(weights) {
		return zero, ErrInvalidInput
	}
	for _, w := range weights {
		if w < zero {
			return zero, ErrNegativeWeight
		}
	}

	verts := c.VerticesSlice()
	if uint64(src)+1 >= uint64(len(verts)) ||
		uint64(dst)+1 >= uint64(len(verts)) {
		return zero, ErrNoPath
	}
	if src == dst {
		*path = appendSelf(*path, src)
		return zero, nil
	}

	for i := range dist {
		dist[i] = zero
		parent[i] = 0
		found[i] = false
	}
	heap.items = heap.items[:0]

	edges := c.EdgesSlice()

	hSrc := h(src)
	if floatInvalid(hSrc) {
		return zero, ErrInvalidInput
	}
	found[uint64(src)] = true
	parent[uint64(src)] = src
	heap.push(hSrc, src)

	popCount := 0
	for heap.len() > 0 {
		if popCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return zero, err
			}
		}
		popCount++
		top := heap.pop()
		if top.node == dst {
			reconstructPathInto(parent, src, dst, path)
			return dist[uint64(dst)], nil
		}
		gCurrent := dist[uint64(top.node)]
		if top.dist != gCurrent+h(top.node) {
			continue
		}
		start := verts[uint64(top.node)]
		end := verts[uint64(top.node)+1]
		for k := start; k < end; k++ {
			nb := edges[k]
			// weights nil for a weightless-mode CSR → zero weight (#1776).
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand := gCurrent + w
			if !found[uint64(nb)] || cand < dist[uint64(nb)] {
				hNb := h(nb)
				if floatInvalid(hNb) {
					return zero, ErrInvalidInput
				}
				dist[uint64(nb)] = cand
				parent[uint64(nb)] = top.node
				found[uint64(nb)] = true
				heap.push(cand+hNb, nb)
			}
		}
	}
	return zero, ErrNoPath
}

// appendSelf returns a slice containing exactly {src}, reusing the
// underlying array of the caller's buffer when possible.
func appendSelf(buf []graph.NodeID, src graph.NodeID) []graph.NodeID {
	if cap(buf) >= 1 {
		buf = buf[:1]
		buf[0] = src
		return buf
	}
	return []graph.NodeID{src}
}

// reconstructPathInto walks parents from dst back to src and writes
// the path into *path (truncating to 0 first; growing as needed).
func reconstructPathInto(parent []graph.NodeID, src, dst graph.NodeID, path *[]graph.NodeID) {
	length := 1
	for cur := dst; cur != src; {
		cur = parent[uint64(cur)]
		length++
	}
	if cap(*path) < length {
		*path = make([]graph.NodeID, length)
	} else {
		*path = (*path)[:length]
	}
	cur := dst
	for i := length - 1; i > 0; i-- {
		(*path)[i] = cur
		cur = parent[uint64(cur)]
	}
	(*path)[0] = src
}

// AStarSource is [AStarCtx] over an [AdjacencySource]: a shortest path from
// src to dst over s's out-arcs guided by the heuristic h, under the same
// admissibility and consistency contracts. It returns the path (both
// endpoints included) and its cost, or [ErrNoPath] when either endpoint is
// absent from s or dst is unreachable.
//
// Weights are checked as they are relaxed: the first NaN or ±Inf weight met
// returns [ErrInvalidInput], the first negative one [ErrNegativeWeight]; a NaN
// or ±Inf heuristic value returns [ErrInvalidInput]. The integer-overflow
// precondition of [AStar] applies unchanged.
//
// The g-score map and the heap are charged to budget before they grow; a
// refusal returns an error wrapping memtrack.ErrPoolExhausted. Everything
// charged is released on return. A nil budget returns [ErrNoBudget]. ctx is
// checked every 4096 heap pops and bounds the reads.
//
// Concurrency: AStarSource owns s for its duration.
func AStarSource[W Weight](ctx context.Context, s AdjacencySource[W], src, dst graph.NodeID,
	h func(graph.NodeID) W, budget *memtrack.Account) ([]graph.NodeID, W, error) {
	defer metrics.Time("search.AStarSource").Stop()
	var zero W
	sb, err := newStateBudget(budget)
	if err != nil {
		return nil, zero, err
	}
	defer sb.release()
	path, cost, err := aStarSourceCore(ctx, s, src, dst, h, &sb)
	if err != nil {
		metrics.IncCounter("search.AStarSource.errors", 1)
		return nil, zero, err
	}
	return path, cost, nil
}

// aStarSourceCore is the body of [AStarSource]; srcEntry.dist is the g-score.
func aStarSourceCore[W Weight](ctx context.Context, s AdjacencySource[W], src, dst graph.NodeID,
	h func(graph.NodeID) W, sb *stateBudget) ([]graph.NodeID, W, error) {
	var zero W
	for _, n := range [2]graph.NodeID{src, dst} {
		ok, err := s.Has(ctx, n)
		if err != nil {
			return nil, zero, err
		}
		if !ok {
			return nil, zero, ErrNoPath
		}
	}
	if src == dst {
		return []graph.NodeID{src}, zero, nil
	}
	hSrc := h(src)
	if floatInvalid(hSrc) {
		return nil, zero, ErrInvalidInput
	}
	unitM, unitH := mapUnit[srcEntry[W]](), sliceUnit[dijkItem[W]]()
	var peakM, peakH int
	if err := sb.admit(1, &peakM, unitM); err != nil {
		return nil, zero, err
	}
	if err := sb.admit(1, &peakH, unitH); err != nil {
		return nil, zero, err
	}
	m := map[graph.NodeID]srcEntry[W]{src: {parent: src}}
	var heap dijkHeap[W]
	heap.push(hSrc, src)
	for pops := 0; heap.len() > 0; pops++ {
		if pops&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return nil, zero, err
			}
		}
		top := heap.pop()
		if top.node == dst {
			parent := func(e srcEntry[W]) graph.NodeID { return e.parent }
			return pathFromParents(m, parent, src, dst), m[dst].dist, nil
		}
		g := m[top.node].dist
		if top.dist != g+h(top.node) {
			continue
		}
		var err error
		for a := range (nodeArcs[W]{s: s, ctx: ctx, node: top.node}).each {
			if err = checkArcWeight(a.Weight); err != nil {
				break
			}
			cand := g + a.Weight
			e, known := m[a.To]
			if known && cand >= e.dist {
				continue
			}
			hNb := h(a.To)
			if floatInvalid(hNb) {
				err = ErrInvalidInput
				break
			}
			if !known {
				if err = sb.admit(len(m)+1, &peakM, unitM); err != nil {
					break
				}
			}
			if err = sb.admit(heap.len()+1, &peakH, unitH); err != nil {
				break
			}
			m[a.To] = srcEntry[W]{dist: cand, parent: top.node}
			heap.push(cand+hNb, a.To)
		}
		if err == nil {
			err = s.Err()
		}
		if err != nil {
			return nil, zero, err
		}
	}
	return nil, zero, ErrNoPath
}
