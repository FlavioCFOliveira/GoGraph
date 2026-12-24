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

// HierholzerUndirected computes an Eulerian circuit (or path) over
// the undirected graph captured by c. c is expected to be a
// symmetric directed CSR (every {u, v} edge with u != v appears as
// both (u, v) and (v, u)), as [csr.CSR.BuildSymmetric] builds it.
//
// Self-loops follow the [csr.CSR.BuildSymmetric] convention: a loop
// {u, u} is ONE arc u->u in c, contributes 2 to the degree of u, and
// appears once in the trail. The number of undirected edges is
// therefore E = (non-loop arcs)/2 + (loop arcs).
//
// Returns the trail as a slice of NodeIDs (length = E + 1) or
// [ErrNoEulerian] when the preconditions are not met. For an
// Eulerian circuit every non-isolated vertex must have even degree;
// for an Eulerian path, exactly two vertices may have odd degree
// (these become the path's endpoints); in both cases the edges must
// form one connected component. A graph without arcs (including one
// without vertices) has no trail start and yields [ErrNoEulerian]
// with a nil trail, as [Hierholzer] does. A non-loop arc without a
// reverse twin (c is not symmetric) also yields [ErrNoEulerian].
func HierholzerUndirected[W any](c *csr.CSR[W]) ([]graph.NodeID, error) {
	defer metrics.Time("search.HierholzerUndirected").Stop()
	res, err := HierholzerUndirectedCtx(context.Background(), c)
	if err != nil {
		metrics.IncCounter("search.HierholzerUndirected.errors", 1)
	}
	return res, err
}

// HierholzerUndirectedCtx is the context-aware variant of
// [HierholzerUndirected], with the same self-loop convention and the
// same [ErrNoEulerian] outcomes, including for a graph without arcs.
// ctx.Err() is checked every 4096 trail steps; on cancellation
// returns (nil, wrapped ctx.Err()).
//
// canonical Hierholzer with twin-edge consumption
func HierholzerUndirectedCtx[W any](ctx context.Context, c *csr.CSR[W]) ([]graph.NodeID, error) {
	defer metrics.Time("search.HierholzerUndirectedCtx").Stop()
	maxID := int(c.MaxNodeID())
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	if maxID == 0 || len(edges) == 0 {
		// No arc: a trail has E+1 >= 1 vertices and needs a start
		// vertex, so the edge-less graph has none (same outcome as the
		// directed Hierholzer).
		metrics.IncCounter("search.HierholzerUndirectedCtx.errors", 1)
		return nil, ErrNoEulerian
	}
	// Build the twin index: twin[k] is the position in edges[] of
	// the reverse-direction copy of edge k; a self-loop is its own
	// twin. A non-loop arc without a reverse copy means c is not an
	// undirected encoding.
	twin, ok := buildUndirectedTwin(verts, edges, maxID)
	if !ok {
		metrics.IncCounter("search.HierholzerUndirectedCtx.errors", 1)
		return nil, ErrNoEulerian
	}
	// Degree: each non-loop arc counts 1 for its source (its twin
	// counts 1 for the other endpoint); a loop arc counts 2 for its
	// vertex. E counts each undirected edge once.
	deg := make([]int, maxID)
	numEdges := 0
	for u := 0; u < maxID; u++ {
		for k := verts[u]; k < verts[u+1]; k++ {
			if int(edges[k]) == u {
				deg[u] += 2
				numEdges += 2
			} else {
				deg[u]++
				numEdges++
			}
		}
	}
	numEdges /= 2
	// Pick start vertex: any odd-degree vertex if exactly two exist;
	// otherwise any non-isolated vertex. Reject more than two
	// odd-degree vertices.
	start, ok := pickUndirectedStart(deg, maxID)
	if !ok {
		metrics.IncCounter("search.HierholzerUndirectedCtx.errors", 1)
		return nil, ErrNoEulerian
	}

	nextEdge := make([]uint64, maxID)
	for i := 0; i < maxID; i++ {
		nextEdge[i] = verts[i]
	}
	consumed := make([]bool, len(edges))
	stack := make([]graph.NodeID, 0, numEdges+1)
	stack = append(stack, graph.NodeID(start))
	trail := make([]graph.NodeID, 0, numEdges+1)
	stepCount := 0
	for len(stack) > 0 {
		if stepCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("search.HierholzerUndirectedCtx.errors", 1)
				return nil, err
			}
		}
		stepCount++
		v := stack[len(stack)-1]
		// Skip already-consumed edges out of v.
		for nextEdge[uint64(v)] < verts[uint64(v)+1] && consumed[nextEdge[uint64(v)]] {
			nextEdge[uint64(v)]++
		}
		if nextEdge[uint64(v)] < verts[uint64(v)+1] {
			k := nextEdge[uint64(v)]
			w := edges[k]
			consumed[k] = true
			consumed[twin[k]] = true
			nextEdge[uint64(v)]++
			stack = append(stack, w)
			continue
		}
		trail = append(trail, v)
		stack = stack[:len(stack)-1]
	}
	if len(trail) != numEdges+1 {
		metrics.IncCounter("search.HierholzerUndirectedCtx.errors", 1)
		return nil, ErrNoEulerian
	}
	for i, j := 0, len(trail)-1; i < j; i, j = i+1, j-1 {
		trail[i], trail[j] = trail[j], trail[i]
	}
	return trail, nil
}

// buildUndirectedTwin returns a per-edge-index slice mapping each
// directed CSR edge to its undirected twin (the slot in the other
// endpoint's adjacency that names this edge in reverse); a self-loop
// u->u is paired with itself. It reports false when some non-loop arc
// has no unpaired reverse arc, i.e. c is not symmetric. The
// algorithm walks every (u, v) once and pairs it with the first
// not-yet-paired (v, u) slot.
func buildUndirectedTwin(verts []uint64, edges []graph.NodeID, maxID int) ([]uint64, bool) {
	twin := make([]uint64, len(edges))
	// claimed[k] tracks whether edges[k] has been paired yet.
	claimed := make([]bool, len(edges))
	for u := 0; u < maxID; u++ {
		for k := verts[u]; k < verts[u+1]; k++ {
			if claimed[k] {
				continue
			}
			v := edges[k]
			if int(v) == u {
				// One arc per loop (csr.CSR.BuildSymmetric): its own twin.
				twin[k] = k
				claimed[k] = true
				continue
			}
			// Find the first unclaimed slot in v's adjacency that
			// points back to u.
			for l := verts[uint64(v)]; l < verts[uint64(v)+1]; l++ {
				if claimed[l] {
					continue
				}
				if int(edges[l]) == u {
					twin[k] = l
					twin[l] = k
					claimed[k] = true
					claimed[l] = true
					break
				}
			}
			if !claimed[k] {
				return nil, false
			}
		}
	}
	return twin, true
}

// pickUndirectedStart returns the start vertex for the Eulerian
// trail: any odd-degree vertex when exactly two such vertices exist,
// otherwise any non-isolated vertex. Reject more than two odd-degree
// vertices.
func pickUndirectedStart(deg []int, maxID int) (int, bool) {
	startCandidate := -1
	oddCount := 0
	for i := 0; i < maxID; i++ {
		if deg[i] == 0 {
			continue
		}
		if deg[i]%2 == 1 {
			startCandidate = i
			oddCount++
		} else if startCandidate == -1 {
			startCandidate = i
		}
	}
	if oddCount != 0 && oddCount != 2 {
		return -1, false
	}
	if startCandidate == -1 {
		return -1, false
	}
	return startCandidate, true
}

// HierholzerUndirectedStore is [HierholzerUndirectedCtx] over the undirected
// projection of the paged store, built from src through filter and run under the
// shared budget (D11a). The trail lists store node ids; no Eulerian trail
// returns [ErrNoEulerian], and so does a projection without arcs (an empty
// store included). A self-loop relationship is one arc of the projection and
// appears once in the trail (see [HierholzerUndirected]).
//
// Working state reserved before the run: the degree and next-arc arrays (8n
// bytes each); the twin index (8 bytes per arc) and the consumed and claimed
// flags (1 byte per arc each); and the DFS stack and the trail, each grown by
// append up to half the arcs plus one.
//
// Errors: [ErrNoBudget] for a nil budget; an error wrapping
// memtrack.ErrPoolExhausted, with nothing allocated past the refusal, when
// budget refuses the projection or the working state; the projection's errors (cancellation, a revoked
// snapshot wrapping mvcc.ErrSnapshotTooOld, a nil kernel wrapping
// csr.ErrProjectionConfig); and the errors of [HierholzerUndirectedCtx].
//
// Concurrency: safe to call concurrently with itself, with any other
// store-backed entry point and with writers of the store; the projection is
// private to the call and released, with the working-state reservation,
// before it returns. The result is not charged after return.
func HierholzerUndirectedStore[W any](ctx context.Context, src storecsr.Source[W], filter storecsr.Filter,
	budget *memtrack.Account) ([]graph.NodeID, error) {
	var out []graph.NodeID
	err := storeproj.Run(ctx, src, filter, storeproj.Undirected, budget,
		func(c *csr.CSR[W], ws *storeproj.WorkingSet) {
			n, _, e := storeproj.Dims(c)
			ws.Array(n, 2*sizeInt)
			ws.Array(e, sizeInt+2*sizeBool)
			ws.Grown(e/2+1, 2*sizeInt)
		},
		func(c *csr.CSR[W]) error {
			var rerr error
			out, rerr = HierholzerUndirectedCtx(ctx, c)
			return rerr
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}
