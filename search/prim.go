package search

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// PrimMST computes a minimum spanning tree of c rooted at src using
// Prim's algorithm with a binary-heap priority queue. The returned
// parent slice maps each NodeID to its predecessor in the tree
// (parent[src] == src; nodes unreachable from src have parent[i] == 0
// but found[i] == false — distinguishable by a parallel found bitmap,
// returned as the third value).
//
// For a connected undirected graph PrimMST and [KruskalMST] return
// trees of identical total weight (the MST weight is unique for
// distinct-weighted inputs, and tied inputs may yield different but
// equally-weighted trees).
//
// c must be symmetric (built with [csr.CSR.BuildSymmetric]): the tree
// grows along out-arcs only. On a directed CSR the result is undefined;
// a node reachable from src only against arc direction stays unreached.
//
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns [ErrInvalidInput] otherwise; integer
// Weight types skip that pass.
//
// Concurrency: PrimMST is safe to invoke concurrently on a shared
// CSR — it allocates its own working storage.
func PrimMST[W Weight](c *csr.CSR[W], src graph.NodeID) (parent []graph.NodeID, found []bool, totalWeight W, err error) {
	defer metrics.Time("search.PrimMST").Stop()
	parent, found, totalWeight, err = PrimMSTCtx(context.Background(), c, src)
	if err != nil {
		metrics.IncCounter("search.PrimMST.errors", 1)
	}
	return parent, found, totalWeight, err
}

// PrimMSTCtx is the context-aware variant of [PrimMST]. ctx.Err() is
// checked every 4096 heap pops; on cancellation returns
// (nil, nil, zero, wrapped ctx.Err()).
func PrimMSTCtx[W Weight](ctx context.Context, c *csr.CSR[W], src graph.NodeID) (parent []graph.NodeID, found []bool, totalWeight W, err error) {
	defer metrics.Time("search.PrimMSTCtx").Stop()
	verts := c.VerticesSlice()
	if uint64(src)+1 >= uint64(len(verts)) {
		return nil, nil, totalWeight, nil
	}
	// Float Weight types: NaN / +/-Inf in an edge weight silently
	// breaks the minEdge comparator. Fail fast at the public
	// boundary; integer W short-circuits in O(1).
	if anyFloatInvalid(c.WeightsSlice()) {
		metrics.IncCounter("search.PrimMSTCtx.errors", 1)
		return nil, nil, totalWeight, ErrInvalidInput
	}
	maxID := uint64(c.MaxNodeID())
	parent = make([]graph.NodeID, maxID)
	found = make([]bool, maxID)
	inTree := make([]bool, maxID)
	// minEdge[v] is the weight of the cheapest known edge connecting
	// v to a tree node; meaningful only when found[v] is true.
	minEdge := make([]W, maxID)
	h := acquireDijkHeap[W](maxID)
	defer releaseDijkHeap(h)
	var zero W
	parent[uint64(src)] = src
	found[uint64(src)] = true
	h.push(zero, src)
	edges := c.EdgesSlice()
	weights := c.WeightsSlice()
	popCount := 0
	for h.len() > 0 {
		if popCount&0xFFF == 0 {
			if cerr := ctx.Err(); cerr != nil {
				metrics.IncCounter("search.PrimMSTCtx.errors", 1)
				return nil, nil, totalWeight, cerr
			}
		}
		popCount++
		top := h.pop()
		if inTree[uint64(top.node)] {
			continue
		}
		inTree[uint64(top.node)] = true
		totalWeight += top.dist
		start := verts[uint64(top.node)]
		end := verts[uint64(top.node)+1]
		for k := start; k < end; k++ {
			nb := edges[k]
			if inTree[uint64(nb)] {
				continue
			}
			var w W
			if weights != nil {
				w = weights[k]
			}
			if !found[uint64(nb)] || w < minEdge[uint64(nb)] {
				minEdge[uint64(nb)] = w
				parent[uint64(nb)] = top.node
				found[uint64(nb)] = true
				h.push(w, nb)
			}
		}
	}
	return parent, found, totalWeight, nil
}

// PrimMSTStore is [PrimMSTCtx] over the undirected projection of the paged
// store, built from src through filter and run under the shared budget (D11a). src
// and the results are store node ids; weights are those src.Decode decodes.
// The parameter named src of [PrimMSTCtx] is root here.
//
// Working state reserved before the run: the parent, found, in-tree and
// minimum-edge arrays ((9 + sizeof W)·n + n bytes) and the lazy-deletion heap
// (one entry per arc plus one, grown by append from an n-entry hint).
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [PrimMSTCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func PrimMSTStore[W Weight](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account, root graph.NodeID) (parent []graph.NodeID, found []bool, totalWeight W, err error) {
	err = storeproj.Run(ctx, src, filter, storeproj.Undirected, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, e := storeproj.Dims(c)
			ws.Array(n, sizeInt+2*sizeBool+elemSize[W]())
			ws.Array(n+2*(e+1), elemSize[dijkItem[W]]())
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			parent, found, totalWeight, rerr = PrimMSTCtx(ctx, c, root)
			return rerr
		})
	if err != nil {
		var zero W
		return nil, nil, zero, err
	}
	return parent, found, totalWeight, nil
}
