package search

import (
	"context"
	"sort"

	"github.com/FlavioCFOliveira/GoGraph/ds"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// MSTEdge identifies one edge in a minimum-spanning-tree result.
// From and To are the endpoints in CSR NodeID space; Weight is the
// edge's weight.
type MSTEdge[W Weight] struct {
	Weight W
	From   graph.NodeID
	To     graph.NodeID
}

// KruskalMST computes a minimum spanning forest of c using Kruskal's
// algorithm (1956): sort all edges by weight ascending, then iterate
// adding each edge that connects two distinct components (tracked
// via a slice-backed Union-Find).
//
// For a connected graph the result has exactly live-1 edges, where
// live is the number of NodeIDs with at least one incident edge; for a
// disconnected graph it has live - numComponents edges. (The count is
// expressed over the live node set rather than the sparse MaxNodeID()
// because ghost padding slots in a Mapper-sharded NodeID space carry no
// edges and cannot join the spanning forest.)
//
// c is expected to be an undirected graph encoded as a symmetric
// directed CSR (every {u, v} edge appears as both (u, v) and (v, u));
// only one direction of each pair is added to the result, chosen
// canonically as u <= v.
//
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns [ErrInvalidInput] otherwise; integer
// Weight types skip that pass.
//
// Concurrency: KruskalMST is safe to invoke from any number of
// goroutines on a shared CSR — it allocates its own working storage.
func KruskalMST[W Weight](c *csr.CSR[W]) (edges []MSTEdge[W], totalWeight W, err error) {
	defer metrics.Time("search.KruskalMST").Stop()
	edges, totalWeight, err = KruskalMSTCtx(context.Background(), c)
	if err != nil {
		metrics.IncCounter("search.KruskalMST.errors", 1)
	}
	return edges, totalWeight, err
}

// KruskalMSTCtx is the context-aware variant of [KruskalMST]. ctx.Err()
// is checked once before the sort and every 4096 edges during the
// scan; on cancellation returns (nil, zero, wrapped ctx.Err()).
//
// The Union-Find universe is sized on the live NodeID count, not on
// MaxNodeID(), so a sparse (shard-amplified) NodeID space cannot inflate
// the disjoint-set storage beyond O(live) (rmp #1474). Result edges are
// reported in the original NodeID space; only the internal union
// arithmetic runs in the compact [0, live) index space.
func KruskalMSTCtx[W Weight](ctx context.Context, c *csr.CSR[W]) (edges []MSTEdge[W], totalWeight W, err error) {
	defer metrics.Time("search.KruskalMSTCtx").Stop()
	if cerr := ctx.Err(); cerr != nil {
		metrics.IncCounter("search.KruskalMSTCtx.errors", 1)
		return nil, totalWeight, cerr
	}
	maxID := int(c.MaxNodeID())
	if maxID <= 1 {
		return nil, totalWeight, nil
	}
	// Float Weight types: NaN / +/-Inf in an edge weight silently
	// breaks the sort comparator (every NaN comparison is false).
	// Fail fast at the public boundary; integer W short-circuits.
	if anyFloatInvalid(c.WeightsSlice()) {
		metrics.IncCounter("search.KruskalMSTCtx.errors", 1)
		return nil, totalWeight, ErrInvalidInput
	}
	// Compact the live NodeID set into a dense [0, live) index space so
	// the Union-Find and the spanning-forest edge budget track the real
	// node count rather than the shard-amplified MaxNodeID().
	mask := c.LiveMask()
	dense := make([]int, maxID)
	live := 0
	for i := 0; i < maxID; i++ {
		if mask[i] {
			dense[i] = live
			live++
		} else {
			dense[i] = -1
		}
	}
	if live <= 1 {
		return nil, totalWeight, nil
	}
	verts := c.VerticesSlice()
	edgeDst := c.EdgesSlice()
	weights := c.WeightsSlice()
	// Collect the upper-triangle of every (u, v) pair.
	cand := make([]MSTEdge[W], 0, len(edgeDst)/2)
	for u := 0; u < maxID; u++ {
		if dense[u] < 0 {
			continue
		}
		for k := verts[u]; k < verts[u+1]; k++ {
			v := int(edgeDst[k])
			if uint64(v) < uint64(u) {
				continue // mirror; emitted when we visited v
			}
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand = append(cand, MSTEdge[W]{From: graph.NodeID(u), To: graph.NodeID(v), Weight: w})
		}
	}
	sort.Slice(cand, func(i, j int) bool { return cand[i].Weight < cand[j].Weight })
	uf := ds.NewSlice(live)
	// A spanning forest over `live` nodes has at most live-1 edges.
	out := make([]MSTEdge[W], 0, live-1)
	for i, e := range cand {
		if i&0xFFF == 0 {
			if cerr := ctx.Err(); cerr != nil {
				metrics.IncCounter("search.KruskalMSTCtx.errors", 1)
				return nil, totalWeight, cerr
			}
		}
		// e.From / e.To are live (only live sources contribute candidates,
		// and an undirected edge's other endpoint is live too), so dense[]
		// yields a valid compact index for both.
		if uf.Union(dense[int(e.From)], dense[int(e.To)]) {
			out = append(out, e)
			totalWeight += e.Weight
			if len(out) == live-1 {
				break
			}
		}
	}
	return out, totalWeight, nil
}

// KruskalMSTStore is [KruskalMSTCtx] over the undirected projection of the
// paged store, built from src through filter and run under the shared budget (D11a).
// Weights are those src.Decode decodes; the edges list store node ids.
//
// Working state reserved before the run: the live mask (n bytes) and the
// dense index (8n bytes), the candidate edges (one MSTEdge per arc), the
// union-find over the live nodes (9 bytes each) and the forest (one MSTEdge
// per live node).
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [KruskalMSTCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func KruskalMSTStore[W Weight](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account) (edges []MSTEdge[W], totalWeight W, err error) {
	err = storeproj.Run(ctx, src, filter, storeproj.Undirected, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, live, e := storeproj.Dims(c)
			edge := elemSize[MSTEdge[W]]()
			ws.Array(n, sizeBool+sizeInt)
			ws.Array(e, edge)
			ws.Array(live, sizeInt+sizeBool+edge)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			edges, totalWeight, rerr = KruskalMSTCtx(ctx, c)
			return rerr
		})
	if err != nil {
		var zero W
		return nil, zero, err
	}
	return edges, totalWeight, nil
}
