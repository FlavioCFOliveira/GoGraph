package search

import (
	"context"
	"errors"
	"runtime"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// ErrNegativeEdgeAPSP is returned by [DijkstraAPSP] when the input
// CSR contains a strictly-negative edge weight. DijkstraAPSP does not
// reweight negative edges; callers with mixed-sign weights and no
// negative cycles should use [JohnsonAPSP] (which reweights via
// Bellman-Ford) or [FloydWarshall].
var ErrNegativeEdgeAPSP = errors.New("search: DijkstraAPSP requires non-negative edge weights")

// DijkstraAPSP computes APSP on c by running [Dijkstra] from every
// live vertex. It accepts only non-negative edge weights.
//
// For graphs with negative edges (but no negative cycle), use
// [JohnsonAPSP] which prefixes a Bellman-Ford reweighting pass and
// runs in O(V * (V + E) * log V), or [FloydWarshall] which tolerates
// them at the cost of O(V^3) work.
//
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns [ErrInvalidInput] otherwise; integer
// Weight types skip that pass.
//
// Complexity: O(V * (V + E) * log V).
func DijkstraAPSP[W Weight](c *csr.CSR[W]) (*APSP[W], error) {
	defer metrics.Time("search.DijkstraAPSP").Stop()
	res, err := DijkstraAPSPCtx(context.Background(), c)
	if err != nil {
		metrics.IncCounter("search.DijkstraAPSP.errors", 1)
	}
	return res, err
}

// DijkstraAPSPCtx is the context-aware variant of [DijkstraAPSP].
// ctx.Err() is checked once per source vertex; on cancellation
// returns (nil, wrapped ctx.Err()).
func DijkstraAPSPCtx[W Weight](ctx context.Context, c *csr.CSR[W]) (*APSP[W], error) {
	defer metrics.Time("search.DijkstraAPSPCtx").Stop()
	// Float Weight types: NaN / +/-Inf in any edge silently breaks
	// every per-source Dijkstra. Fail fast at the public boundary
	// (each inner Dijkstra would re-detect it but at higher cost);
	// integer W short-circuits in O(1).
	if anyFloatInvalid(c.WeightsSlice()) {
		metrics.IncCounter("search.DijkstraAPSPCtx.errors", 1)
		return nil, ErrInvalidInput
	}
	maxID := int(c.MaxNodeID())
	mask := c.LiveMask()
	compact := make([]int, maxID)
	live := 0
	for i := 0; i < maxID; i++ {
		if mask[i] {
			compact[i] = live
			live++
		} else {
			compact[i] = -1
		}
	}
	out := &APSP[W]{
		live:    live,
		maxID:   maxID,
		compact: compact,
		dist:    make([]W, live*live),
		found:   make([]bool, live*live),
	}
	if live == 0 {
		return out, nil
	}
	for i := 0; i < live; i++ {
		idx := i*live + i
		out.found[idx] = true
	}
	for src := 0; src < maxID; src++ {
		si := compact[src]
		if si < 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.DijkstraAPSPCtx.errors", 1)
			return nil, err
		}
		if src&0x3F == 0 {
			runtime.Gosched()
		}
		d, err := DijkstraCtx(ctx, c, graph.NodeID(src))
		if err != nil {
			metrics.IncCounter("search.DijkstraAPSPCtx.errors", 1)
			if errors.Is(err, ErrNegativeWeight) {
				return nil, ErrNegativeEdgeAPSP
			}
			return nil, err
		}
		for dst := 0; dst < maxID; dst++ {
			di := compact[dst]
			if di < 0 {
				continue
			}
			if v, ok := d.Distance(graph.NodeID(dst)); ok {
				idx := si*live + di
				out.dist[idx] = v
				out.found[idx] = true
			}
		}
	}
	return out, nil
}

// JohnsonAPSP computes APSP on c using Johnson's algorithm: a
// Bellman-Ford reweighting pass from a virtual zero-weight source
// computes a potential h(v); the original edge weights are reweighted
// to w'(u,v) = w(u,v) + h(u) - h(v); a Dijkstra from every live
// vertex on the reweighted (non-negative) graph yields d'(u,v); the
// original distances are recovered via d(u,v) = d'(u,v) - h[u] + h[v].
//
// Compared to [DijkstraAPSP] which rejects negative edges, JohnsonAPSP
// accepts arbitrary signed edge weights and reports a negative cycle
// reachable from any source via [ErrNegativeCycle]. Compared to
// [FloydWarshall] which is O(V^3), Johnson is O(V * (V + E) * log V)
// — strictly better on sparse graphs (E = O(V)).
//
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns [ErrInvalidInput] otherwise; integer
// Weight types skip that pass. The gate sits at Johnson's public
// boundary so callers get a single point of failure (the inner
// Bellman-Ford reweighting would otherwise re-detect it at higher
// cost).
//
// Floating-point caveat: when W is a floating-point type, the
// reweight/recover arithmetic w(u,v) + h(u) - h(v) followed by
// d'(u,v) - h[u] + h[v] can accumulate ULP-level rounding error,
// so the recovered d(u,v) may differ from [FloydWarshall]'s output
// by a small tolerance. Integer Weight types reproduce
// [FloydWarshall] exactly.
//
// Integer-Weight overflow precondition. Johnson is the most
// overflow-exposed shortest-path routine here: the potential h(v) is a
// cumulative shortest-path distance, the reweight w(u,v) + h(u) - h(v)
// and the recover d'(u,v) - h[u] + h[v] each combine three such terms,
// and the inner Dijkstra accumulates over the reweighted graph. For an
// integer Weight type the caller must ensure that every intermediate
// (the deepest potential, the reweighted-path distance, and the
// recovered distance) fits W; otherwise the arithmetic wraps and the
// reported distances are silently wrong. The NaN/+-Inf gate covers only
// floating-point W. A development build with -tags gograph_debug adds an
// assertion to both the Bellman-Ford reweighting pass and the reweighted
// per-source Dijkstra that panics on a cumulative-distance wraparound;
// the production hot path carries no such check.
//
// Concurrency: JohnsonAPSP is safe for any number of concurrent
// invocations on a shared, immutable CSR.
//
// Complexity: O(V * (V + E) * log V) for the Dijkstra pass plus
// O(V * E) for the Bellman-Ford pass (SPFA worst-case bound).
func JohnsonAPSP[W Weight](c *csr.CSR[W]) (*APSP[W], error) {
	defer metrics.Time("search.JohnsonAPSP").Stop()
	res, err := JohnsonAPSPCtx(context.Background(), c)
	if err != nil {
		metrics.IncCounter("search.JohnsonAPSP.errors", 1)
	}
	return res, err
}

// JohnsonAPSPCtx is the context-aware variant of [JohnsonAPSP].
// ctx.Err() is checked on entry to the Bellman-Ford reweighting pass and
// every 4096 dequeues thereafter, then once per source vertex during the
// Dijkstra pass; on cancellation returns (nil, the raw ctx.Err()). A
// cancelled context outranks [ErrNegativeCycle].
func JohnsonAPSPCtx[W Weight](ctx context.Context, c *csr.CSR[W]) (*APSP[W], error) {
	defer metrics.Time("search.JohnsonAPSPCtx").Stop()
	p, err := johnsonPrepare[W](ctx, c)
	if err != nil {
		metrics.IncCounter("search.JohnsonAPSPCtx.errors", 1)
		return nil, err
	}
	if p.out.live == 0 {
		return p.out, nil
	}

	// Reweighted Dijkstra from every live vertex. We use the same
	// pooled state machinery as Dijkstra to keep per-source allocation
	// down to the heap items themselves (which the per-W sync.Pool
	// amortises). dijkstraCoreWithWeights reads the reweighted slice
	// in place of c.WeightsSlice().
	st := acquireDijkstra[W](uint64(p.maxID))
	defer releaseDijkstra(st)
	for src := 0; src < p.maxID; src++ {
		if p.compact[src] < 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.JohnsonAPSPCtx.errors", 1)
			return nil, err
		}
		if src&0x3F == 0 {
			runtime.Gosched()
		}
		if err := johnsonDijkstraSource[W](ctx, c, p, src, st); err != nil {
			metrics.IncCounter("search.JohnsonAPSPCtx.errors", 1)
			return nil, err
		}
	}
	return p.out, nil
}

// johnsonPlan bundles the immutable, source-independent products of
// Johnson's reweighting prologue. Every field is read-only once
// [johnsonPrepare] returns, so it is safe to share by pointer across
// the per-source workers of [JohnsonAPSPParallelCtx]: the only mutable
// state during the Dijkstra pass is each source's own disjoint output
// row (out.dist / out.found) plus the worker's private dijkstraState.
type johnsonPlan[W Weight] struct {
	out        *APSP[W]
	compact    []int
	h          []W // Johnson potential h(v)
	reweighted []W // w'(u,v) = w(u,v) + h(u) - h(v), parallel to c.EdgesSlice()
	live       int
	maxID      int
}

// johnsonPrepare runs the source-independent prologue of Johnson's
// algorithm: the NaN/Inf gate, live-mask compaction, the virtual-source
// Bellman-Ford reweighting pass (h), and the reweighted edge-weight
// view. It is shared verbatim by the serial [JohnsonAPSPCtx] and the
// parallel [JohnsonAPSPParallelCtx] so both compute bit-identical
// potentials and reweighted edges.
//
// canonical Johnson prologue: NaN/Inf gate + live-mask compaction + virtual-source BF + reweight
func johnsonPrepare[W Weight](ctx context.Context, c *csr.CSR[W]) (johnsonPlan[W], error) {
	// Float Weight types: NaN / +/-Inf in any edge silently corrupts
	// both the BF reweighting potential h and every per-source
	// Dijkstra. Fail fast at the public boundary so callers see a
	// single point of failure; integer W short-circuits in O(1).
	if anyFloatInvalid(c.WeightsSlice()) {
		return johnsonPlan[W]{}, ErrInvalidInput
	}
	maxID := int(c.MaxNodeID())
	mask := c.LiveMask()
	compact := make([]int, maxID)
	live := 0
	for i := 0; i < maxID; i++ {
		if mask[i] {
			compact[i] = live
			live++
		} else {
			compact[i] = -1
		}
	}
	out := &APSP[W]{
		live:    live,
		maxID:   maxID,
		compact: compact,
		dist:    make([]W, live*live),
		found:   make([]bool, live*live),
	}
	if live == 0 {
		return johnsonPlan[W]{out: out, compact: compact, live: live, maxID: maxID}, nil
	}
	for i := 0; i < live; i++ {
		idx := i*live + i
		out.found[idx] = true
	}

	// Bellman-Ford reweighting pass. Conceptually we add a synthetic
	// source s with zero-weight edges to every vertex and compute the
	// shortest-path potential h(v) = delta(s, v). Equivalently, we
	// seed every vertex with dist=0 and run SPFA: any vertex that
	// can be relaxed to a strictly negative value drags its
	// reachable component down; a negative cycle is detected when
	// any vertex enters the worklist more than V times.
	h := make([]W, maxID)
	if err := bellmanFordVirtualSource[W](ctx, c, h); err != nil {
		return johnsonPlan[W]{}, err
	}

	// Build the reweighted edge-weights view. By Johnson's lemma all
	// w'(u,v) = w(u,v) + h(u) - h(v) are non-negative when there is
	// no negative cycle reachable from the virtual source.
	weights := c.WeightsSlice()
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	// Size by len(edges), not len(weights): a weightless-mode CSR has nil
	// weights (len 0) but real edges; the absent column is the zero weight (#1776).
	reweighted := make([]W, len(edges))
	for u := 0; u < maxID; u++ {
		start := verts[u]
		end := verts[u+1]
		for k := start; k < end; k++ {
			v := uint64(edges[k])
			var w W
			if weights != nil {
				w = weights[k]
			}
			reweighted[k] = w + h[u] - h[v]
		}
	}
	return johnsonPlan[W]{
		out:        out,
		compact:    compact,
		live:       live,
		maxID:      maxID,
		h:          h,
		reweighted: reweighted,
	}, nil
}

// johnsonDijkstraSource runs the reweighted Dijkstra from a single
// source src and recovers the original distances into src's row of
// p.out. st is caller-owned working storage (one per goroutine in the
// parallel variant); only p.out's row for compact[src] is written, so
// distinct sources touch disjoint output cells and the result is
// independent of the order — and concurrency — in which sources run.
func johnsonDijkstraSource[W Weight](ctx context.Context, c *csr.CSR[W], p johnsonPlan[W], src int, st *dijkstraState[W]) error {
	if err := dijkstraCoreWithWeights[W](
		ctx, c, p.reweighted, graph.NodeID(src),
		st.dist[:p.maxID], st.parent[:p.maxID], st.found[:p.maxID], &st.heap,
	); err != nil {
		return err
	}
	// Recover original distances: d(src, dst) = d'(src, dst) - h[src] + h[dst].
	si := p.compact[src]
	hsrc := p.h[src]
	for dst := 0; dst < p.maxID; dst++ {
		di := p.compact[dst]
		if di < 0 {
			continue
		}
		if !st.found[dst] {
			continue
		}
		idx := si*p.live + di
		p.out.dist[idx] = st.dist[dst] - hsrc + p.h[dst]
		p.out.found[idx] = true
	}
	return nil
}

// bellmanFordVirtualSource computes the Johnson potential h(v) for
// every NodeID v in c. Conceptually we add a synthetic source s
// connected to every vertex with a zero-weight edge and run Bellman-
// Ford from s; the resulting h satisfies h(v) <= h(u) + w(u, v) for
// every edge (u, v), which is exactly the inequality Johnson's lemma
// needs.
//
// Implementation: SPFA seeded with every vertex in the worklist and
// dist[*] = 0. A negative cycle reachable from any vertex (and
// therefore from the virtual source) is detected by the
// relaxes[v] > maxID guard inherited from [bellmanFordCore].
//
// Pre-condition: len(h) == int(c.MaxNodeID()).
//
// virtual-source SPFA with SLF + negative-cycle counter and ctx-yield path
func bellmanFordVirtualSource[W Weight](ctx context.Context, c *csr.CSR[W], h []W) error {
	maxID := uint64(c.MaxNodeID())
	if maxID == 0 {
		return nil
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	weights := c.WeightsSlice()

	var zero W
	for i := range h {
		h[i] = zero
	}

	// SPFA with SLF on a circular deque, primed with every vertex.
	bufSize := 1
	for bufSize < int(maxID)+1 {
		bufSize <<= 1
	}
	if bufSize < 8 {
		bufSize = 8
	}
	dq := make([]graph.NodeID, bufSize)
	mask := bufSize - 1
	head := 0
	tail := 0
	inQueue := make([]bool, maxID)
	relaxes := make([]uint32, maxID)
	for v := uint64(0); v < maxID; v++ {
		dq[tail] = graph.NodeID(v)
		tail = (tail + 1) & mask
		inQueue[v] = true
		relaxes[v] = 1
	}

	yieldCtr := 0
	for head != tail {
		// Check the stride mask BEFORE incrementing, so the poll lands on
		// iteration 0. This prologue runs ahead of either Johnson entry
		// point's own per-source poll, so with the reverse order a graph
		// whose reweighting pass finished in under 4096 dequeues returned
		// this pass's terminal ErrNegativeCycle in preference to the context
		// error -- the two Johnson entries were the only ones of nine APSP /
		// shortest-path entry points that failed to honour a dead context on
		// a negative-cycle input (rmp #2593). The check-then-increment idiom
		// matches dijkstra.go and prim.go.
		if yieldCtr&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		yieldCtr++
		v := dq[head]
		head = (head + 1) & mask
		inQueue[uint64(v)] = false
		dv := h[uint64(v)]
		start := verts[uint64(v)]
		end := verts[uint64(v)+1]
		for k := start; k < end; k++ {
			nb := uint64(edges[k])
			// weights nil for a weightless-mode CSR → zero weight (#1776).
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand := dv + w
			// Debug builds (-tags gograph_debug) trap an integer
			// cumulative-distance overflow in Johnson's reweighting
			// pass here; a no-op otherwise.
			assertNoRelaxOverflow(dv, w, cand)
			if cand < h[nb] {
				h[nb] = cand
				if !inQueue[nb] {
					relaxes[nb]++
					if uint64(relaxes[nb]) > maxID {
						return ErrNegativeCycle
					}
					// SLF: cheaper tentative goes to the front so we
					// pop it sooner and minimise re-relaxation downstream.
					if head != tail && cand < h[uint64(dq[head])] {
						head = (head - 1) & mask
						dq[head] = graph.NodeID(nb)
					} else {
						dq[tail] = graph.NodeID(nb)
						tail = (tail + 1) & mask
					}
					inQueue[nb] = true
				}
			}
		}
	}
	return nil
}

// DijkstraAPSPStore is [DijkstraAPSPCtx] over the outgoing projection of the
// paged store, built from src through filter and run under the shared budget (D11a).
// Weights are those src.Decode decodes; the matrix is queried with store node
// ids.
//
// Working state reserved before the run: the live mask (n bytes), the
// compact index (8n bytes), the distance and reachability matrices
// (live² · (sizeof W + 1) bytes), which the returned [APSP] keeps, and the
// scratch of one single-source Dijkstra run.
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [DijkstraAPSPCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func DijkstraAPSPStore[W Weight](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account) (*APSP[W], error) {
	var out *APSP[W]
	err := storeproj.Run(ctx, src, filter, storeproj.Outgoing, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, live, e := storeproj.Dims(c)
			apspState[W](ws, n, live)
			dijkstraScratch(ws, 1, n, e, elemSize[W](), elemSize[dijkItem[W]]())
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = DijkstraAPSPCtx(ctx, c)
			return rerr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// JohnsonAPSPStore is [JohnsonAPSPCtx] over the outgoing projection of the
// paged store, built from src through filter and run under the shared budget (D11a).
// Weights are those src.Decode decodes; the matrix is queried with store node
// ids.
//
// Working state reserved before the run: that of [DijkstraAPSPStore], plus
// the Johnson potentials (n · sizeof W bytes), the reweighted arcs
// (sizeof W bytes per arc) and the Bellman–Ford queue, flags and relaxation
// counters.
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [JohnsonAPSPCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func JohnsonAPSPStore[W Weight](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account) (*APSP[W], error) {
	var out *APSP[W]
	err := storeproj.Run(ctx, src, filter, storeproj.Outgoing, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, live, e := storeproj.Dims(c)
			johnsonState[W](ws, n, live, e, 1)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = JohnsonAPSPCtx(ctx, c)
			return rerr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// apspState declares the state every all-pairs algorithm allocates: the live
// mask, the compact index and the live × live distance and reachability
// matrices.
func apspState[W Weight](ws *storeproj.WorkingSet, n, live uint64) {
	ws.Array(n, sizeBool+sizeInt)
	ws.Matrix(live, live, elemSize[W]()+sizeBool)
}

// johnsonState declares the state of [JohnsonAPSPCtx] and
// [JohnsonAPSPParallelCtx] with workers concurrent Dijkstra runs: the
// all-pairs matrices, the potentials, the reweighted arcs, the Bellman–Ford
// circular deque (a power of two of at most 2(n+1) slots), flags and
// counters, the source list and the Dijkstra scratch of every worker.
func johnsonState[W Weight](ws *storeproj.WorkingSet, n, live, e, workers uint64) {
	wSize := elemSize[W]()
	apspState[W](ws, n, live)
	ws.Array(n, wSize+sizeBool+sizeInt4)
	ws.Array(e, wSize)
	ws.Array(2*(n+1), sizeInt)
	ws.Array(live, sizeInt)
	dijkstraScratch(ws, workers, n, e, wSize, elemSize[dijkItem[W]]())
}
