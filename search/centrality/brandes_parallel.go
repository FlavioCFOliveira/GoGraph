package centrality

import (
	"context"
	"fmt"
	"runtime"
	"runtime/pprof"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// BetweennessParallel computes the exact (unweighted) betweenness
// centrality of every NodeID in c using the Brandes algorithm
// parallelised across sources. Each worker goroutine processes a
// disjoint range of source vertices, accumulating into its own
// private centrality buffer; the final reduction sums these buffers
// into the returned slice.
//
// Output is deterministic for a fixed numWorkers value. Due to
// non-associative floating-point addition, the result may differ from
// [Betweenness] by up to ~1e-12 per node when numWorkers > 1; the
// two agree within this numerical tolerance. For exact bit-identity
// with the serial result, use [Betweenness] directly.
//
// numWorkers <= 0 picks runtime.GOMAXPROCS(0). For tiny graphs (V
// below ~1024) the parallel overhead dominates and the serial
// [Betweenness] is preferable.
func BetweennessParallel[W any](c *csr.CSR[W], numWorkers int) []float64 {
	defer metrics.Time("search.centrality.BetweennessParallel").Stop()
	out, _ := BetweennessParallelCtx(context.Background(), c, numWorkers)
	return out
}

// BetweennessParallelCtx is the context-aware variant of
// [BetweennessParallel]. ctx cancellation is checked once per
// source vertex inside every worker; on cancellation returns
// (nil, wrapped ctx.Err()).
func BetweennessParallelCtx[W any](ctx context.Context, c *csr.CSR[W], numWorkers int) ([]float64, error) {
	defer metrics.Time("search.centrality.BetweennessParallelCtx").Stop()
	n := int(c.MaxNodeID())
	cb := make([]float64, n)
	if n == 0 {
		return cb, nil
	}
	if numWorkers <= 0 {
		numWorkers = runtime.GOMAXPROCS(0)
	}
	if numWorkers > n {
		numWorkers = n
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	// In-degrees are read-only and identical for every worker, so
	// compute them once and share the slice; each worker still builds
	// its own arena (the only mutable state) over this shared bound.
	indeg := computeInDegrees(n, verts, edges)

	// Cancellation cascade: any worker that observes ctx.Err() (or
	// fails its work) calls cancel() on the shared cancellable
	// context, which propagates the cancellation to every sibling
	// worker via their per-source ctx.Err() poll. Without this the
	// surviving workers would continue iterating their source range
	// after the parent ctx was already cancelled, wasting CPU.
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		err error
		cb  []float64
	}
	results := make([]result, numWorkers)
	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			pprof.Do(workCtx, pprof.Labels("component", "betweenness-parallel", "worker", fmt.Sprintf("%d", w)),
				func(wCtx context.Context) {
					localCB := make([]float64, n)
					sigma := make([]float64, n)
					dist := make([]int, n)
					delta := make([]float64, n)
					// Each worker owns a private predecessor arena —
					// predArena is not safe for concurrent use, so it
					// must never be shared across workers. The shared
					// indeg slice is read-only.
					pred := newPredArena(n, indeg)
					queue := make([]int, 0, n)
					stack := make([]int, 0, n)
					for s := w; s < n; s += numWorkers {
						if err := wCtx.Err(); err != nil {
							results[w].err = err
							cancel()
							return
						}
						queue, stack = brandesSource(s, n, verts, edges, sigma, dist, delta, pred, localCB, queue, stack)
					}
					results[w].cb = localCB
				})
		}(w)
	}
	wg.Wait()
	for _, r := range results {
		if r.err != nil {
			metrics.IncCounter("search.centrality.BetweennessParallelCtx.errors", 1)
			return nil, r.err
		}
	}
	// Deterministic final reduce: sum every worker's localCB in
	// worker-id order.
	for w := 0; w < numWorkers; w++ {
		for i := 0; i < n; i++ {
			cb[i] += results[w].cb[i]
		}
	}
	return cb, nil
}

// Silence the linter for the unused graph import on builds where it
// would otherwise complain — it's used inside brandesSource which
// lives in the same package.
var _ graph.NodeID

// BetweennessParallelStore is [BetweennessParallelCtx] over a projection of
// the paged store, built from src through filter and run under the
// shared budget (D11a); proj selects the convention the
// [csr.CSR] entry point leaves to its caller: [search.ProjectOutgoing] for
// the CSR as stored, [search.ProjectIncoming] for its reverse,
// [search.ProjectUndirected] for its symmetric closure.
// numWorkers is as for [BetweennessParallel]; scores are indexed by store
// node id.
//
// Working state reserved before the run: the shared score vector and
// in-degrees (8n bytes each), and the sweep state of [BetweennessStore] per
// worker, the worker count being numWorkers resolved as the parallel entry point resolves it (GOMAXPROCS when ≤ 0), capped at n.
//
// Errors: [search.ErrNoBudget] for a nil budget; [search.ErrProjection] for
// an undeclared projection; an error wrapping memtrack.ErrPoolExhausted,
// with nothing allocated past the refusal, when budget refuses the
// projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [BetweennessParallelCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func BetweennessParallelStore[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	proj search.Projection, budget *memtrack.Account, numWorkers int) ([]float64, error) {
	var out []float64
	err := storeproj.Run(ctx, src, filter, storeproj.Projection(proj), budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, e := storeproj.Dims(c)
			ws.Array(n, 2*stateWord)
			brandesState(ws, storeproj.Workers(numWorkers, n), n, e, 0)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = BetweennessParallelCtx(ctx, c, numWorkers)
			return rerr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}
