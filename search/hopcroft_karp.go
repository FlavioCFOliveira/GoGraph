package search

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/search/internal/storeproj"
)

// Matching is the result of [HopcroftKarp].
//
// Matching is safe for concurrent reads.
type Matching struct {
	// MatchL maps each left vertex (index in [0, nLeft)) to its matched
	// right vertex, or ^graph.NodeID(0) if unmatched.
	MatchL []graph.NodeID
	// MatchR is the symmetric map from right vertex (index in
	// [0, MaxNodeID)) to its matched left vertex, or ^graph.NodeID(0) if
	// unmatched.
	MatchR []graph.NodeID
	// Size is the number of matched edges.
	Size int
}

// HopcroftKarp computes a maximum-cardinality matching on the
// bipartite graph derived from c and nLeft:
//
//   - the left side is the NodeIDs [0, nLeft);
//   - the right side is a separate copy of every NodeID [0, MaxNodeID);
//   - every arc u→v of c with u < nLeft is an edge between left u and
//     right v; out-arcs of NodeIDs at or above nLeft are ignored.
//
// The two sides are independent roles: an arc whose destination is
// below nLeft is accepted, and that NodeID can then be matched once as
// a left vertex and once as a right vertex. When the left NodeIDs are
// [0, nLeft) and every arc runs from them to NodeIDs at or above nLeft,
// this is the ordinary bipartite matching of that graph. Passing
// nLeft = MaxNodeID matches every NodeID's out-arcs against a copy of
// all NodeIDs, which suits CSRs whose partition is not a dense id range.
//
// Complexity O(E * sqrt(V)).
func HopcroftKarp[W any](c *csr.CSR[W], nLeft int) Matching {
	defer metrics.Time("search.HopcroftKarp").Stop()
	out, _ := HopcroftKarpCtx(context.Background(), c, nLeft)
	return out
}

// HopcroftKarpCtx is the context-aware variant of [HopcroftKarp].
// ctx.Err() is checked at every phase boundary (BFS-layer + DFS-augment
// pair); on cancellation returns (zero Matching, wrapped ctx.Err()).
//
// Returns [ErrInvalidInput] (wrapped) when nLeft is negative or exceeds
// c.MaxNodeID(), which would cause an index-out-of-range panic in the inner
// loop (the sibling [HungarianCtx] validates its analogous bound the same way).
func HopcroftKarpCtx[W any](ctx context.Context, c *csr.CSR[W], nLeft int) (Matching, error) {
	defer metrics.Time("search.HopcroftKarpCtx").Stop()
	maxID := int(c.MaxNodeID())
	if nLeft < 0 || nLeft > maxID {
		return Matching{}, fmt.Errorf("search: HopcroftKarp: nLeft %d exceeds MaxNodeID %d: %w",
			nLeft, maxID, ErrInvalidInput)
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()

	matchL := make([]graph.NodeID, nLeft)
	matchR := make([]graph.NodeID, maxID)
	for i := range matchL {
		matchL[i] = ^graph.NodeID(0)
	}
	for i := range matchR {
		matchR[i] = ^graph.NodeID(0)
	}
	dist := make([]int, nLeft)
	stack := make([]hkFrame, 0, nLeft)
	size := 0
	for {
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.HopcroftKarpCtx.errors", 1)
			return Matching{}, err
		}
		queue := bfsLayer(matchL, matchR, dist, verts, edges, nLeft)
		if !queue {
			break
		}
		for u := 0; u < nLeft; u++ {
			if matchL[u] == ^graph.NodeID(0) {
				var ok bool
				ok, stack = dfsAugment(graph.NodeID(u), matchL, matchR, dist, verts, edges, nLeft, stack)
				if ok {
					size++
				}
			}
		}
	}
	return Matching{MatchL: matchL, MatchR: matchR, Size: size}, nil
}

// bfsLayer assigns dist[u] to every free left vertex u and to every
// left vertex reachable via an unmatched -> matched -> unmatched ...
// chain of edges of length-2. Returns true when at least one
// augmenting path exists.
func bfsLayer(matchL, matchR []graph.NodeID, dist []int, verts []uint64, edges []graph.NodeID, nLeft int) bool {
	queue := make([]int, 0, nLeft)
	for u := 0; u < nLeft; u++ {
		if matchL[u] == ^graph.NodeID(0) {
			dist[u] = 0
			queue = append(queue, u)
		} else {
			dist[u] = -1
		}
	}
	found := false
	for k := 0; k < len(queue); k++ {
		u := queue[k]
		for e := verts[u]; e < verts[u+1]; e++ {
			v := edges[e]
			pair := matchR[uint64(v)]
			if pair == ^graph.NodeID(0) {
				found = true
				continue
			}
			if dist[uint64(pair)] == -1 {
				dist[uint64(pair)] = dist[u] + 1
				queue = append(queue, int(pair))
			}
		}
	}
	return found
}

// hkFrame is one frame of the explicit DFS stack maintained by
// [dfsAugment]. u is a left-side vertex; eIdx is the index of the
// edge currently being tried at u.
type hkFrame struct {
	u    graph.NodeID
	eIdx uint64
}

// dfsAugment walks one augmenting path from src using an explicit
// stack — the recursive variant would grow the goroutine stack
// through several boundaries at V=1e7 bipartite scale (CLAUDE.md
// mandates iterative DFS on hot paths). On success the matches are
// applied along the entire stacked path before returning true; on
// failure dist[u] = -1 for every dead-ended left vertex (matches the
// recursive variant). stack is reused across calls — pass the
// previous slice and capture the returned header.
func dfsAugment(src graph.NodeID, matchL, matchR []graph.NodeID, dist []int, verts []uint64, edges []graph.NodeID, nLeft int, stack []hkFrame) (bool, []hkFrame) {
	stack = append(stack[:0], hkFrame{u: src, eIdx: verts[uint64(src)]})
	for {
		li := len(stack) - 1
		if li < 0 {
			return false, stack
		}
		u := stack[li].u
		eIdx := stack[li].eIdx
		end := verts[uint64(u)+1]
		// Walk usable edges at u without going through the heap on
		// every step.
		for eIdx < end {
			v := edges[eIdx]
			pair := matchR[uint64(v)]
			if pair == ^graph.NodeID(0) {
				// Free right vertex: apply matches along the stacked
				// path (including the current u -> v).
				stack[li].eIdx = eIdx
				for i := li; i >= 0; i-- {
					f := stack[i]
					vAt := edges[f.eIdx]
					matchL[uint64(f.u)] = vAt
					matchR[uint64(vAt)] = f.u
				}
				return true, stack
			}
			if int(pair) < nLeft && dist[uint64(pair)] == dist[uint64(u)]+1 {
				stack[li].eIdx = eIdx
				stack = append(stack, hkFrame{u: pair, eIdx: verts[uint64(pair)]})
				goto next
			}
			eIdx++
		}
		// Exhausted u — dead-end. Pop and advance parent's edge.
		dist[uint64(u)] = -1
		stack = stack[:li]
		if li > 0 {
			stack[li-1].eIdx++
		}
	next:
	}
}

// HopcroftKarpStore is [HopcroftKarpCtx] over the outgoing projection of the
// paged store, built from src through filter and run under the shared budget (D11a).
// The left side is the store node ids [0, nLeft) and the right side a copy of
// every id, with the same arc rules as [HopcroftKarp].
//
// Working state reserved before the run: the right matching (8n bytes) and,
// per left node, the left matching and BFS layer (8 bytes each) and the DFS
// stack and BFS queue, grown by append; nLeft is capped at n for sizing.
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [HopcroftKarpCtx] (an nLeft outside [0, MaxNodeID] wraps [ErrInvalidInput]).
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func HopcroftKarpStore[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account, nLeft int) (Matching, error) {
	var out Matching
	err := storeproj.Run(ctx, src, filter, storeproj.Outgoing, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, _ := storeproj.Dims(c)
			left := min(uint64(max(nLeft, 0)), n)
			ws.Array(n, sizeInt)
			ws.Array(left, 2*sizeInt)
			ws.Grown(left, elemSize[hkFrame]()+sizeInt)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = HopcroftKarpCtx(ctx, c, nLeft)
			return rerr
		})
	if err != nil {
		return Matching{}, err
	}
	return out, nil
}
