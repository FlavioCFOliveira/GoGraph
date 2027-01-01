package search

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// KCore computes the coreness number of every vertex in c via the
// Batagelj-Zaversnik 2003 linear-time peeling algorithm. The result
// is a NodeID-indexed slice; ghost slots (no incident edge) report 0
// — the same coreness as a live but degree-0 vertex.
//
// The coreness of v is the largest k such that v belongs to a
// connected k-core of c. The algorithm proceeds by repeatedly
// peeling the lowest-degree vertex, recording its current degree as
// its coreness, and decrementing the remaining degree of each of
// its neighbours. Total time is O(V + E) via bucket-list peeling.
//
// c must be symmetric (built with [csr.CSR.BuildSymmetric]): the
// degree of a vertex is its out-degree in c. On a directed CSR the
// result is undefined (a directed 3-cycle yields coreness 1, not the
// undirected coreness 2).
//
// Concurrency: KCore is safe to invoke concurrently on a shared CSR.
func KCore[W any](c *csr.CSR[W]) []int {
	defer metrics.Time("search.KCore").Stop()
	out, _ := KCoreCtx(context.Background(), c)
	return out
}

// KCoreCtx is the context-aware variant of [KCore]. ctx.Err() is
// checked on entry to the peel loop and every 4096 peeled vertices
// thereafter; on cancellation returns (nil, the raw ctx.Err()).
//
// canonical Batagelj-Zaversnik bucket-peel
func KCoreCtx[W any](ctx context.Context, c *csr.CSR[W]) ([]int, error) {
	defer metrics.Time("search.KCoreCtx").Stop()
	n := int(c.MaxNodeID())
	if n == 0 {
		return nil, nil
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()

	deg := make([]int, n)
	maxDeg := 0
	for v := 0; v < n; v++ {
		d := int(verts[v+1] - verts[v])
		deg[v] = d
		if d > maxDeg {
			maxDeg = d
		}
	}
	// Bucket sort. bin[d] holds the starting offset of bucket d in
	// vert; vert is a permutation of [0, n) ordered ascending by
	// current degree; pos[v] is v's current index in vert. The
	// classical B-Z technique: count, prefix-sum to obtain starts,
	// fill (incrementing bin[d] as each vertex lands), then back-
	// shift bin to recover the start-of-bucket invariant used by
	// the peel loop.
	bin := make([]int, maxDeg+2)
	for v := 0; v < n; v++ {
		bin[deg[v]+1]++
	}
	for d := 1; d <= maxDeg+1; d++ {
		bin[d] += bin[d-1]
	}
	vert := make([]int, n)
	pos := make([]int, n)
	for v := 0; v < n; v++ {
		p := bin[deg[v]]
		vert[p] = v
		pos[v] = p
		bin[deg[v]]++
	}
	for d := maxDeg; d > 0; d-- {
		bin[d] = bin[d-1]
	}
	bin[0] = 0
	coreness := make([]int, n)
	peelCount := 0
	for i := 0; i < n; i++ {
		// Check the stride mask BEFORE incrementing, so the poll lands on
		// iteration 0 and cancellation is honoured on a graph that peels in
		// fewer than 4096 steps. The reverse order made the real threshold
		// the CSR's QUANTISED slot count -- MaxNodeID() >= 4096, not the live
		// vertex count -- so every smaller graph was blind (rmp #2593); the
		// check-then-increment idiom matches dijkstra.go and prim.go.
		if peelCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("search.KCoreCtx.errors", 1)
				return nil, err
			}
		}
		peelCount++
		v := vert[i]
		coreness[v] = deg[v]
		// Decrement each neighbour u with strictly higher current
		// degree, sliding u one slot earlier in vert.
		for k := verts[v]; k < verts[v+1]; k++ {
			u := int(edges[k])
			if deg[u] > deg[v] {
				du := deg[u]
				// Swap u with the vertex at bin[du] (the start of
				// u's current degree bucket).
				w := vert[bin[du]]
				if u != w {
					vert[pos[u]] = w
					vert[bin[du]] = u
					pos[w] = pos[u]
					pos[u] = bin[du]
				}
				bin[du]++
				deg[u]--
			}
		}
	}
	return coreness, nil
}

// KCoreStore is [KCoreCtx] over the undirected projection of the paged store
// (the coreness of the graph with every relationship read in both
// directions), built from src through filter and run under the shared budget (D11a).
// The result is indexed by store node id.
//
// Working state reserved before the run: the degree, vertex-order,
// position and coreness arrays (8n bytes each) and the degree buckets
// (8·(maximum degree + 2) bytes).
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [KCoreCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func KCoreStore[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account) ([]int, error) {
	var out []int
	err := storeproj.Run(ctx, src, filter, storeproj.Undirected, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, _ := storeproj.Dims(c)
			verts := c.VerticesSlice()
			var maxDeg uint64
			for v := uint64(0); v < n; v++ {
				maxDeg = max(maxDeg, verts[v+1]-verts[v])
			}
			ws.Matrix(4, n, sizeInt)
			ws.Array(maxDeg+2, sizeInt)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = KCoreCtx(ctx, c)
			return rerr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}
