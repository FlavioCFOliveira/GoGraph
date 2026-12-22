package centrality

import (
	"context"
	"math"
	"runtime"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// WeightedBetweenness computes the weighted betweenness centrality
// of every NodeID in c using Dijkstra-augmented Brandes (Brandes
// 2001 §3, weighted variant). Edge weights must be finite and
// strictly positive.
//
// Complexity is O(V * (E log V)) for binary-heap-backed Dijkstra
// per source. The result is not normalised; callers wanting the
// classical 1 / ((n-1)(n-2)) factor can divide externally.
//
// Input contract. Returns [ErrInvalidInput] when any edge weight is
// NaN or +/-Inf; returns [ErrNonPositiveWeight] when any edge weight
// is zero or negative (zero-weight edges can silently corrupt path
// counts σ when two predecessors settle at equal distance). A CSR
// that has edges and no weight column (a nil [csr.CSR.WeightsSlice])
// has weight zero on every edge, so it returns [ErrNonPositiveWeight].
//
// As for [Betweenness], the number of shortest paths between two nodes
// does not limit the result.
//
// Concurrency: WeightedBetweenness is safe to invoke concurrently
// on a shared CSR.
func WeightedBetweenness(c *csr.CSR[float64]) ([]float64, error) {
	defer metrics.Time("search.centrality.WeightedBetweenness").Stop()
	return WeightedBetweennessCtx(context.Background(), c)
}

// WeightedBetweennessCtx is the context-aware variant of
// [WeightedBetweenness]. ctx.Err() is checked once per source vertex;
// on cancellation returns (nil, wrapped ctx.Err()).
func WeightedBetweennessCtx(ctx context.Context, c *csr.CSR[float64]) ([]float64, error) {
	defer metrics.Time("search.centrality.WeightedBetweennessCtx").Stop()
	n := int(c.MaxNodeID())
	cb := make([]float64, n)
	if n == 0 {
		return cb, nil
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	weights := c.WeightsSlice()
	if err := validateBrandesWeights(weights, len(edges)); err != nil {
		metrics.IncCounter("search.centrality.WeightedBetweennessCtx.errors", 1)
		return nil, err
	}
	sigma := make([]float64, n)
	dist := make([]float64, n)
	delta := make([]float64, n)
	// Flat predecessor arena (shared #1515 infrastructure) instead of a
	// slice-of-slices: one contiguous backing sized to the in-degrees, with no
	// per-vertex inner slice and no per-source re-growth.
	pred := newPredArena(n, computeInDegrees(n, verts, edges))
	stack := make([]int, 0, n)
	h := newWeightedHeap(n)

	for s := 0; s < n; s++ {
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.centrality.WeightedBetweennessCtx.errors", 1)
			return nil, err
		}
		if s&0x3F == 0 {
			runtime.Gosched()
		}
		weightedBrandesSource(s, n, verts, edges, weights, sigma, dist, delta, pred, cb, &stack, h)
	}
	return cb, nil
}

// validateBrandesWeights checks the weight column of a CSR of the given number
// of edges at the public boundary: NaN and Inf silently corrupt sigma and dist,
// and a weight that is not positive breaks the settling order the path counts
// rely on. A missing column stands for the zero weight on every edge, as in
// package search (rmp #1776, #3798).
func validateBrandesWeights(weights []float64, edges int) error {
	if len(weights) == 0 && edges > 0 {
		return ErrNonPositiveWeight
	}
	for _, w := range weights {
		if math.IsNaN(w) || math.IsInf(w, 0) {
			return ErrInvalidInput
		}
		if w <= 0 {
			return ErrNonPositiveWeight
		}
	}
	return nil
}

func weightedBrandesSource(s, n int, verts []uint64, edges []graph.NodeID, weights, sigma, dist, delta []float64, pred *predArena, cb []float64, stack *[]int, h *weightedHeap) {
	// Fold the per-vertex predecessor-cursor reset into the same O(n) sweep that
	// re-initialises sigma/dist/delta, returning each region's write cursor to
	// its fixed base (identical to the unweighted brandesSource).
	for i := 0; i < n; i++ {
		sigma[i] = 0
		dist[i] = math.Inf(1)
		delta[i] = 0
		pred.pos[i] = pred.off[i]
	}
	sigma[s] = 1
	dist[s] = 0
	*stack = (*stack)[:0]
	h.reset()
	h.push(s, 0)
	for h.len() > 0 {
		v, dv := h.pop()
		if dv > dist[v] {
			continue
		}
		*stack = append(*stack, v)
		for k := verts[v]; k < verts[v+1]; k++ {
			w := int(edges[k])
			ew := weights[k]
			cand := dv + ew
			if cand < dist[w] {
				dist[w] = cand
				sigma[w] = sigma[v]
				// Strictly shorter path: discard w's predecessors recorded at the
				// previous distance, then record v as the sole predecessor.
				pred.reset(w)
				pred.add(w, v)
				h.push(w, cand)
			} else if cand == dist[w] {
				sigma[w] += sigma[v]
				pred.add(w, v)
			}
		}
	}
	if overflowed(*stack, sigma) {
		scaledDependencies(s, *stack, pred, sigma, dist, delta, cb)
		return
	}
	flat := pred.flat
	for i := len(*stack) - 1; i >= 0; i-- {
		w := (*stack)[i]
		// Walk w's predecessor region as a contiguous flat scan in insertion
		// order, matching the former `range pred[w]` so the dependency sum
		// accumulates identically and stays bit-identical.
		for _, v := range flat[pred.off[w]:pred.pos[w]] {
			delta[v] += (sigma[v] / sigma[w]) * (1 + delta[w])
		}
		if w != s {
			cb[w] += delta[w]
		}
	}
}

// weightedHeap is a small binary min-heap keyed by float64
// distance, used exclusively by [WeightedBetweennessCtx]. Inline
// pair storage avoids pointer chasing in the hot loop.
type weightedHeap struct {
	items []weightedHeapItem
}

type weightedHeapItem struct {
	node int
	dist float64
}

func newWeightedHeap(cap0 int) *weightedHeap {
	return &weightedHeap{items: make([]weightedHeapItem, 0, cap0)}
}

func (h *weightedHeap) reset()   { h.items = h.items[:0] }
func (h *weightedHeap) len() int { return len(h.items) }

func (h *weightedHeap) push(node int, dist float64) {
	h.items = append(h.items, weightedHeapItem{node: node, dist: dist})
	i := len(h.items) - 1
	for i > 0 {
		p := (i - 1) / 2
		if h.items[p].dist <= h.items[i].dist {
			break
		}
		h.items[p], h.items[i] = h.items[i], h.items[p]
		i = p
	}
}

func (h *weightedHeap) pop() (node int, dist float64) {
	top := h.items[0]
	last := len(h.items) - 1
	h.items[0] = h.items[last]
	h.items = h.items[:last]
	if len(h.items) == 0 {
		return top.node, top.dist
	}
	i := 0
	for {
		l := 2*i + 1
		r := 2*i + 2
		smallest := i
		if l < len(h.items) && h.items[l].dist < h.items[smallest].dist {
			smallest = l
		}
		if r < len(h.items) && h.items[r].dist < h.items[smallest].dist {
			smallest = r
		}
		if smallest == i {
			break
		}
		h.items[smallest], h.items[i] = h.items[i], h.items[smallest]
		i = smallest
	}
	return top.node, top.dist
}

// WeightedBetweennessStore is [WeightedBetweennessCtx] over a projection of
// the paged store, built from src through filter and run under the
// shared budget (D11a); proj selects the convention the
// [csr.CSR] entry point leaves to its caller: [search.ProjectOutgoing] for
// the CSR as stored, [search.ProjectIncoming] for its reverse,
// [search.ProjectUndirected] for its symmetric closure.
// Weights are those src.Decode decodes; scores are indexed by store node id.
//
// Working state reserved before the run: that of [BetweennessStore] plus the
// Dijkstra heap (16 bytes per arc plus one, grown by append from an n-entry
// hint).
//
// Errors: [search.ErrNoBudget] for a nil budget; [search.ErrProjection] for
// an undeclared projection; an error wrapping memtrack.ErrPoolExhausted,
// with nothing allocated past the refusal, when budget refuses the
// projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [WeightedBetweennessCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func WeightedBetweennessStore(ctx context.Context, src storecsr.Source[float64], filter storecsr.Filter,
	proj search.Projection, budget *memtrack.Account) ([]float64, error) {
	var out []float64
	err := storeproj.Run(ctx, src, filter, storeproj.Projection(proj), budget,
		func(c *csr.CSR[float64], ws *storeproj.WorkingSet) {
			n, _, e := storeproj.Dims(c)
			ws.Array(n, stateWord) // in-degrees
			brandesState(ws, 1, n, e, uint64(unsafe.Sizeof(weightedHeapItem{})))
		},
		func(c *csr.CSR[float64]) error {
			var rerr error
			out, rerr = WeightedBetweennessCtx(ctx, c)
			return rerr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}
