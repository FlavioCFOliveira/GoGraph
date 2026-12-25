package search

import (
	"context"
	"errors"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrResourceBudgetExceeded is returned by [KShortestPathsLooplessCtxWithOpts]
// when the MaxPops or MaxQueueBytes limit is reached before k paths are found.
var ErrResourceBudgetExceeded = errors.New("search: resource budget exceeded")

// KShortestPathsLooplessOpts configures optional resource guards for
// [KShortestPathsLooplessCtxWithOpts]. Zero values mean no limit.
type KShortestPathsLooplessOpts struct {
	// MaxPops is the maximum number of priority-queue pops allowed.
	// When reached, the call returns (partial, ErrResourceBudgetExceeded).
	MaxPops int
	// MaxQueueBytes is the approximate maximum bytes the priority queue
	// may hold. Approximated as sum(len(path)) * 8 across all live
	// entries; when exceeded the call returns (partial, ErrResourceBudgetExceeded).
	MaxQueueBytes int64
}

// KShortestPathsLoopless computes up to k loopless shortest paths
// from src to dst in c using a best-first expansion over the implicit
// loopless-path tree. Each priority-queue entry is a (cost, path)
// pair; popping the cheapest entry that ends at dst yields the next
// k-shortest path. The loopless guard excludes any expansion whose
// neighbour is already present in the popped path.
//
// # Multigraph semantics
//
// KShortestPathsLoopless enumerates EDGE-DISTINCT paths: parallel relationships
// between the same ordered node pair are distinct routes, so two returned paths
// may share the same node sequence with different total costs. On a multigraph
// it therefore returns MORE paths than [YenKShortest], which collapses parallel
// edges to their minimum-weight edge and enumerates NODE-SIMPLE paths. A caller
// that dedups results by node sequence should use YenKShortest instead
// (rmp #1967).
//
// USE THE RIGHT ENTRY POINT. This bare function is UNBOUNDED and its worst
// case is exponential in V (see "Complexity and resource budget" below), so it
// is appropriate ONLY for small, trusted graphs where every k-th path is
// wanted. For untrusted, arbitrary, or large/spatial-grid inputs, use the
// resource-bounded [KShortestPathsLooplessCtxWithOpts] (a MaxPops /
// MaxQueueBytes budget), or the polynomial [YenKShortest] — O(K·V·(E+V log V)),
// flat on grids where this enumerator blows up.
//
// # Complexity and resource budget
//
// The algorithm expands the implicit loopless-path tree in best-first
// order. In the worst case it must pop every prefix path cheaper than
// the k-th s-t shortest path; that set can be exponential in V.
// Concrete example: a diamond-chain of depth D plus a single expensive
// s-t shortcut forces 2^D pops even for k=2.
//
// This bare entry is UNBOUNDED: it has no error return and runs until it
// finds k paths or exhausts the (possibly exponential) candidate set. On
// untrusted or arbitrary graphs you MUST instead call
// [KShortestPathsLooplessCtxWithOpts] with a MaxPops and/or MaxQueueBytes
// bound (or at least drive [KShortestPathsLooplessCtx] under a deadline
// context). A default pop budget is deliberately NOT imposed on this entry:
// it cannot signal truncation (no error return, so a cap would silently drop
// paths), and no single pop budget is correct across all graph sizes and k —
// the explicit WithOpts bound is the supported, observable remedy.
//
// This is NOT the heap-of-heaps construction of Eppstein 1998 ("Finding
// the k Shortest Paths", SIAM J. Comput.). That algorithm builds an
// implicit graph D(G) over sidetrack edges of the shortest-path tree
// and achieves O(m + n log n + k); the implementation here is the
// simpler best-first enumeration that GoGraph has historically shipped
// under the EppsteinKShortest name. See [EppsteinKShortest] for the
// deprecated alias preserved for backwards compatibility.
//
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns nil through the simple entry (and
// [ErrInvalidInput] through the Ctx variant) otherwise; integer
// Weight types skip that pass.
//
// Safe for concurrent use against an immutable CSR; the call holds no
// shared state across invocations.
//
// Deprecated: this bare entry is unbounded and worst-case exponential in V (see
// "Complexity and resource budget" above) and it cannot signal truncation, so on
// arbitrary, untrusted, large, or spatial-grid inputs it is a
// super-polynomial-blowup foot-gun. For those inputs use the bounded, cancellable
// [KShortestPathsLooplessCtxWithOpts] (a MaxPops / MaxQueueBytes budget that
// surfaces [ErrResourceBudgetExceeded]), or the polynomial [YenKShortest]
// (O(K·V·(E+V log V)); YenKShortest is node-simple and collapses parallel edges,
// so it returns fewer, node-distinct paths than the edge-distinct enumeration
// here). This function is retained for backwards compatibility and remains
// appropriate only for small, trusted graphs.
func KShortestPathsLoopless[W Weight](c *csr.CSR[W], src, dst graph.NodeID, k int) []YenPath[W] {
	defer metrics.Time("search.KShortestPathsLoopless").Stop()
	out, _ := KShortestPathsLooplessCtx(context.Background(), c, src, dst, k)
	return out
}

// KShortestPathsLooplessCtx is the context-aware variant of
// [KShortestPathsLoopless]. ctx.Err() is checked on entry and every 4096
// heap pops thereafter; on cancellation returns (the paths completed so
// far, the raw ctx.Err()), and nil paths when none had completed. A
// cancelled context outranks [ErrInvalidInput].
//
// For an explicit resource cap use [KShortestPathsLooplessCtxWithOpts].
func KShortestPathsLooplessCtx[W Weight](ctx context.Context, c *csr.CSR[W], src, dst graph.NodeID, k int) ([]YenPath[W], error) {
	defer metrics.Time("search.KShortestPathsLooplessCtx").Stop()
	return KShortestPathsLooplessCtxWithOpts(ctx, c, src, dst, k, KShortestPathsLooplessOpts{})
}

// KShortestPathsLooplessCtxWithOpts is the context-aware, resource-bounded
// variant of [KShortestPathsLoopless].
//
// ctx.Err() is checked on entry and every 4096 heap pops thereafter; on
// cancellation returns (the paths completed so far, the raw ctx.Err()),
// and nil paths when none had completed. A cancelled context outranks
// [ErrInvalidInput].
//
// opts.MaxPops, when positive, caps the total number of priority-queue
// pops. opts.MaxQueueBytes, when positive, caps the approximate memory
// held by the priority queue (estimated as sum of path lengths × 8 bytes).
// When either limit is reached the call returns any paths found so far
// together with [ErrResourceBudgetExceeded].
//
// canonical best-first k-shortest with NaN/Inf gate + loopless guard + resource caps
func KShortestPathsLooplessCtxWithOpts[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	src, dst graph.NodeID,
	k int,
	opts KShortestPathsLooplessOpts,
) ([]YenPath[W], error) {
	defer metrics.Time("search.KShortestPathsLooplessCtxWithOpts").Stop()
	// Entry poll, before any work. This is THE implementation of the loopless
	// k-shortest family -- KShortestPathsLooplessCtx and the deprecated
	// EppsteinKShortestCtx both delegate here -- and it is the family whose
	// runtime is unbounded and worst-case exponential in V, so it is the one
	// that most needs to honour a dead context. Until rmp #2593 the pop loop
	// below was the SOLE poll site, so every early return here, and every
	// enumeration that finished in under 4096 pops, ignored cancellation
	// entirely. A cancelled context outranks the early returns and
	// [ErrInvalidInput].
	if err := ctx.Err(); err != nil {
		metrics.IncCounter("search.KShortestPathsLooplessCtxWithOpts.errors", 1)
		return nil, err
	}
	if k <= 0 {
		return nil, nil
	}
	verts := c.VerticesSlice()
	if uint64(src)+1 >= uint64(len(verts)) || uint64(dst)+1 >= uint64(len(verts)) {
		return nil, nil
	}
	if src == dst {
		return []YenPath[W]{{Nodes: []graph.NodeID{src}, Cost: 0}}, nil
	}
	edges := c.EdgesSlice()
	weights := c.WeightsSlice()
	// Float Weight types: NaN / +/-Inf silently corrupts cost-ordered
	// PQ comparisons. Fail fast; integer W short-circuits in O(1).
	if anyFloatInvalid(weights) {
		metrics.IncCounter("search.KShortestPathsLooplessCtxWithOpts.errors", 1)
		return nil, ErrInvalidInput
	}
	pq := &looplessPQ[W]{}
	seedPath := []graph.NodeID{src}
	pq.pushItem(looplessItem[W]{cost: 0, path: seedPath})
	pq.totalPathLen += int64(len(seedPath))
	result := make([]YenPath[W], 0, k)
	tick := 0
	for pq.Len() > 0 && len(result) < k {
		// Check the stride mask BEFORE incrementing, so the poll lands on
		// iteration 0 (rmp #2593); the check-then-increment idiom matches
		// dijkstra.go and prim.go. tick is still incremented ahead of the
		// MaxPops guard below, so the budget admits exactly the same number
		// of pops as before.
		if tick&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("search.KShortestPathsLooplessCtxWithOpts.errors", 1)
				return partialOrNil(result), err
			}
		}
		tick++
		// MaxPops guard: checked after each pop.
		if opts.MaxPops > 0 && tick > opts.MaxPops {
			return partialOrNil(result), ErrResourceBudgetExceeded
		}
		top := pq.popItem()
		pq.totalPathLen -= int64(len(top.path))
		last := top.path[len(top.path)-1]
		if last == dst {
			result = append(result, YenPath[W]{Nodes: top.path, Cost: top.cost})
			continue
		}
		start := verts[uint64(last)]
		end := verts[uint64(last)+1]
		for kk := start; kk < end; kk++ {
			nb := edges[kk]
			if pathContains(top.path, nb) {
				continue
			}
			var w W
			if weights != nil {
				w = weights[kk]
			}
			newPath := make([]graph.NodeID, len(top.path)+1)
			copy(newPath, top.path)
			newPath[len(newPath)-1] = nb
			item := looplessItem[W]{cost: top.cost + w, path: newPath}
			pq.pushItem(item)
			pq.totalPathLen += int64(len(newPath))
		}
		// MaxQueueBytes guard: checked after the expansion of each pop.
		if opts.MaxQueueBytes > 0 && pq.totalPathLen*8 > opts.MaxQueueBytes {
			return partialOrNil(result), ErrResourceBudgetExceeded
		}
	}
	return partialOrNil(result), nil
}

// partialOrNil returns results if non-empty, nil otherwise.
// Callers that find no paths should return nil, not an empty slice.
func partialOrNil[W Weight](results []YenPath[W]) []YenPath[W] {
	if len(results) == 0 {
		return nil
	}
	return results
}

// pathContains reports whether p contains v. Linear scan; for the
// short paths this routine produces (length << V) the constant beats a
// per-pop bitmap allocation.
func pathContains(p []graph.NodeID, v graph.NodeID) bool {
	for _, n := range p {
		if n == v {
			return true
		}
	}
	return false
}

// looplessItem is one priority-queue entry.
type looplessItem[W Weight] struct {
	cost W
	path []graph.NodeID
}

// looplessPQ is the heap-interface adapter — kept private so callers
// can't accidentally bypass the loopless guard.
//
// totalPathLen tracks the sum of path lengths across all live items;
// used by KShortestPathsLooplessCtxWithOpts to estimate queue memory.
// The caller is responsible for updating totalPathLen around Push/Pop
// calls (done in KShortestPathsLooplessCtxWithOpts directly so the
// heap.Interface delegates remain allocation-free).
type looplessPQ[W Weight] struct {
	items        []looplessItem[W]
	totalPathLen int64
}

func (h looplessPQ[W]) Len() int { return len(h.items) }

// pushItem inserts it and sifts it up. It is the monomorphic replacement for
// container/heap.Push: no any-boxing of the item (which carries a path slice),
// so a queue push allocates nothing beyond the backing-slice growth. The
// min-heap ordering on cost matches the former Less, and the sift prefers the
// existing element on ties (strict <), so the pop sequence — and the k shortest
// paths returned — is unchanged.
func (h *looplessPQ[W]) pushItem(it looplessItem[W]) {
	h.items = append(h.items, it)
	s := h.items
	i := len(s) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if s[parent].cost <= s[i].cost {
			break
		}
		s[parent], s[i] = s[i], s[parent]
		i = parent
	}
}

// popItem removes and returns the minimum-cost item, sifting the moved tail
// down. The caller must ensure the queue is non-empty.
func (h *looplessPQ[W]) popItem() looplessItem[W] {
	s := h.items
	n := len(s)
	top := s[0]
	s[0] = s[n-1]
	s = s[:n-1]
	i := 0
	for {
		l, r := 2*i+1, 2*i+2
		smallest := i
		if l < len(s) && s[l].cost < s[smallest].cost {
			smallest = l
		}
		if r < len(s) && s[r].cost < s[smallest].cost {
			smallest = r
		}
		if smallest == i {
			break
		}
		s[i], s[smallest] = s[smallest], s[i]
		i = smallest
	}
	h.items = s
	return top
}

// KShortestPathsLooplessSource is [KShortestPathsLooplessCtxWithOpts] over an
// [AdjacencySource]: up to k edge-distinct loopless paths from src to dst over
// s's out-arcs by best-first expansion of the loopless-path tree, with the
// same multigraph semantics, resource guards (opts) and return conventions
// (the paths found so far with [ErrResourceBudgetExceeded] or the ctx error;
// nil when none). It returns nil when either endpoint is absent from s.
//
// Weights are checked as they are met: the first NaN or ±Inf weight returns
// [ErrInvalidInput] with the paths found so far.
//
// Every queued path is charged to budget before it is queued and uncharged
// when it is dropped; a refusal returns the paths found so far with an error
// wrapping memtrack.ErrPoolExhausted. Everything charged is released on
// return; the returned paths are the caller's, bounded by k. A nil budget
// returns [ErrNoBudget]. ctx is checked on entry and every 4096 pops and
// bounds the reads.
//
// Concurrency: KShortestPathsLooplessSource owns s for its duration.
func KShortestPathsLooplessSource[W Weight](ctx context.Context, s AdjacencySource[W], src, dst graph.NodeID, k int,
	opts KShortestPathsLooplessOpts, budget *memtrack.Account) ([]YenPath[W], error) {
	defer metrics.Time("search.KShortestPathsLooplessSource").Stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sb, err := newStateBudget(budget)
	if err != nil {
		return nil, err
	}
	defer sb.release()
	if k <= 0 {
		return nil, nil
	}
	for _, n := range [2]graph.NodeID{src, dst} {
		ok, err := s.Has(ctx, n)
		if err != nil || !ok {
			return nil, err
		}
	}
	if src == dst {
		return []YenPath[W]{{Nodes: []graph.NodeID{src}, Cost: 0}}, nil
	}
	itemBytes := func(pathLen int) int64 {
		return int64(pathLen)*int64(unsafe.Sizeof(graph.NodeID(0))) + sliceUnit[looplessItem[W]]()
	}
	if err := sb.charge(itemBytes(1)); err != nil {
		return nil, err
	}
	pq := &looplessPQ[W]{}
	pq.pushItem(looplessItem[W]{path: []graph.NodeID{src}})
	pq.totalPathLen = 1
	result := make([]YenPath[W], 0, k)
	tick := 0
	for pq.Len() > 0 && len(result) < k {
		if tick&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return partialOrNil(result), err
			}
		}
		tick++
		if opts.MaxPops > 0 && tick > opts.MaxPops {
			return partialOrNil(result), ErrResourceBudgetExceeded
		}
		top := pq.popItem()
		pq.totalPathLen -= int64(len(top.path))
		last := top.path[len(top.path)-1]
		if last == dst {
			// The path moves to the result; its charge stays until return.
			result = append(result, YenPath[W]{Nodes: top.path, Cost: top.cost})
			continue
		}
		var err error
		for a := range (nodeArcs[W]{s: s, ctx: ctx, node: last}).each {
			if pathContains(top.path, a.To) {
				continue
			}
			if floatInvalid(a.Weight) {
				err = ErrInvalidInput
				break
			}
			if err = sb.charge(itemBytes(len(top.path) + 1)); err != nil {
				break
			}
			newPath := make([]graph.NodeID, len(top.path)+1)
			copy(newPath, top.path)
			newPath[len(top.path)] = a.To
			pq.pushItem(looplessItem[W]{cost: top.cost + a.Weight, path: newPath})
			pq.totalPathLen += int64(len(newPath))
		}
		if err == nil {
			err = s.Err()
		}
		if err != nil {
			return partialOrNil(result), err
		}
		sb.uncharge(itemBytes(len(top.path)))
		if opts.MaxQueueBytes > 0 && pq.totalPathLen*8 > opts.MaxQueueBytes {
			return partialOrNil(result), ErrResourceBudgetExceeded
		}
	}
	return partialOrNil(result), nil
}
