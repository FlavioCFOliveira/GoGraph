// Package csr provides an immutable Compressed Sparse Row (CSR) view
// of a graph for read-mostly analytical workloads.
//
// CSR stores adjacency as two parallel arrays: vertices, a length V+1
// offsets array such that the out-neighbours of node id occupy the
// half-open range edges[vertices[id]:vertices[id+1]]; and edges
// itself, a flat array of NodeIDs sorted by source. Weighted graphs
// additionally carry a parallel weights array of the same length as
// edges.
//
// The layout is the de-facto standard for high-performance graph
// analytics (Mehlhorn-Sanders, GraphBLAS, GAP, Gunrock). Because the
// arrays are contiguous and source-sorted, full-graph scans achieve
// peak memory bandwidth; because the structure is immutable, reads
// are completely lock-free and trivially safe under any level of
// concurrency.
package csr

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// CSR is an immutable compressed-sparse-row adjacency snapshot.
//
// CSR is safe for concurrent reads by any number of goroutines and
// requires no synchronisation: the backing arrays are not mutated
// after [BuildFromAdjList] returns.
type CSR[W any] struct {
	vertices []uint64       // offsets, length len(vertices); vertices[i] = start of node-i out-neighbours, vertices[len-1] = total edges
	edges    []graph.NodeID // length size; out-neighbours sorted by source
	weights  []W            // parallel to edges; nil when W is zero-size (struct{}) OR the source adjacency is weightless (see BuildFromAdjList)
	handles  []uint64       // parallel to edges; nil unless the source carries per-slot stable edge handles (see HandlesSlice)
	order    uint64         // number of distinct nodes in the snapshot
	size     uint64         // number of edges in the snapshot

	// symmetric records that [CSR.BuildSymmetric] or
	// [BuildSymmetricFromAdjList] built the snapshot. It is set once at
	// construction and never changed, so it needs no synchronisation. false
	// means "not known to be symmetric", never "asymmetric".
	symmetric bool

	// res is the memory reservation a budgeted build charged for the arrays
	// above ([BuildFromStore], [CSR.BuildReverseBudget],
	// [CSR.BuildSymmetricBudget]); nil for every unbudgeted builder.
	// [CSR.Release] returns it. Set once at construction.
	res *reservation
}

// BuildFromAdjList constructs an immutable CSR snapshot of the
// adjacency stored in adj. The build is consistent against any single
// quiescent state of adj; callers responsible for ingestion typically
// invoke this once their writers have completed.
//
// Complexity is O(V + E) work plus O(V + E) memory for the resulting
// arrays. The function performs no concurrent fan-out and never
// blocks the caller on adjacency mutations.
//
// BuildFromAdjList is tombstone-agnostic: it faithfully reflects the raw
// adjacency it is given. When the source is an [lpg.Graph]'s adjacency that may
// hold nodes removed via RemoveNode (which tombstones the node but does not
// strip its incident edges), those nodes' arcs would survive into the snapshot
// as ghost edges. Callers building a search snapshot from such a graph must use
// [BuildFromAdjListLive] with the graph's live-node predicate (#1790).
func BuildFromAdjList[N comparable, W any](adj *adjlist.AdjList[N, W]) *CSR[W] {
	return BuildFromAdjListLive(adj, nil)
}

// BuildFromAdjListCtx is [BuildFromAdjList] honouring ctx: it polls ctx every
// [buildPollEvery] node ids in each pass over the adjacency, and between the
// passes, and returns nil and ctx.Err() once ctx is done. A build that
// completes returns exactly the CSR [BuildFromAdjList] returns.
//
// It exists for the offline bulk publish (store/bulkimport), whose build runs
// for seconds on a large graph and must stop promptly when the caller is
// cancelled (rmp #3303). A ctx that can never be cancelled (Done() == nil)
// costs nothing beyond [BuildFromAdjList].
//
// The caller's obligations are [BuildFromAdjList]'s: it reads the current
// adjacency and must exclude writers for the duration.
func BuildFromAdjListCtx[N comparable, W any](ctx context.Context, adj *adjlist.AdjList[N, W]) (*CSR[W], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := buildFromAdjListRawPoll(adj, adjlist.At{}, ctx.Done())
	if c == nil {
		return nil, ctx.Err()
	}
	return c, nil
}

// buildPollEvery is how many node ids [BuildFromAdjListCtx] visits between two
// polls of its context. A power of two, so the test is a mask. 65 536 ids is
// well under a millisecond of build work, so cancellation lands promptly while
// the poll stays invisible in the build's cost.
const buildPollEvery = 1 << 16

// cancelled reports whether done is closed, without blocking. A nil done (a
// context that can never be cancelled) is never closed.
func cancelled(done <-chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// BuildFromAdjListAsOf is [BuildFromAdjListLive] resolving every adjacency entry
// as it stood at startTS for a reader running as txID, rather than as it stands
// now.
//
// # Why a snapshot build has to exist
//
// A CSR is the topology its consumers expand over — nothing downstream of it
// re-checks an arc's visibility — so under MVCC it must describe the READER's
// instant. Building from the current adjacency instead lets a read observe an
// edge committed after its snapshot started, which is an isolation violation
// and not a stale-cache annoyance (rmp #2293).
//
// # It is also REPEATABLE, which the present-reading build is not
//
// The entry visible at a fixed startTS is immutable, and the reclamation
// horizon pins it for as long as the reader holds its slot, so pass one and
// pass two resolve the SAME entry for every node. A build that reads the
// current entry twice has no such guarantee: a writer landing between the
// passes makes pass two find arcs pass one did not count. That is why the
// present-reading path needs the surplus-arc stop below and this one does not.
//
// live is applied exactly as [BuildFromAdjListLive] applies it, and callers
// pass a predicate resolved at the same instant.
//
// Complexity is O(V + E), and on a graph with no live version the per-entry
// resolution is one atomic load plus one uncontended gate read — what the
// present-reading build already costs.
//
// # What selecting the instant costs
//
// Measured, benchstat n=6, Apple M4: the branch selecting the arm costs the
// isolated build 4.89% geomean against the pre-MVCC build. It does NOT reach
// query time — the 960k-edge cypher_scale Expand1Hop trio moves +0.62% geomean
// with every individual result statistically indistinguishable (p=0.55, 0.22,
// 0.84) — because the build is a small share of a query and the pair cache
// amortises it across queries. That is the documented price of closing the
// isolation violation above.
func BuildFromAdjListAsOf[N comparable, W any](
	adj *adjlist.AdjList[N, W], live func(graph.NodeID) bool, startTS, txID uint64,
) *CSR[W] {
	return buildFromAdjList(adj, live, adjlist.At{Versioned: true, StartTS: startTS, TxID: txID})
}

// BuildFromAdjListLive is [BuildFromAdjList] with an optional liveness filter:
// any arc whose source or destination fails live is omitted from the snapshot,
// so a CSR built from an [lpg.Graph] holding tombstoned-but-not-stripped nodes
// reflects exactly the live topology rather than ghost edges (#1790).
//
// When live is nil the build is identical to [BuildFromAdjList] — the common,
// zero-overhead fast path. lpg callers pass [lpg.Graph.LiveNodeFilter], which
// returns nil when the graph carries no tombstones, so a tombstone-free graph
// never pays the per-arc predicate cost. Complexity is O(V + E) either way.
//
// It reads the CURRENT entry of every node, so the caller must exclude writers
// for the duration — see [BuildFromAdjListAsOf] for the snapshot build, which
// needs no such exclusion.
func BuildFromAdjListLive[N comparable, W any](adj *adjlist.AdjList[N, W], live func(graph.NodeID) bool) *CSR[W] {
	return buildFromAdjList(adj, live, adjlist.At{})
}

// buildFromAdjList is the body of [BuildFromAdjListLive] and
// [BuildFromAdjListAsOf], which differ only in the instant each entry resolves
// at.
//
// two-pass build with optional per-arc liveness branch.
func buildFromAdjList[N comparable, W any](
	adj *adjlist.AdjList[N, W], live func(graph.NodeID) bool, at adjlist.At,
) *CSR[W] {
	if live == nil {
		return buildFromAdjListRaw(adj, at)
	}
	maxID := uint64(adj.MaxNodeID())
	if maxID == 0 {
		return &CSR[W]{vertices: []uint64{0}}
	}

	vertices := make([]uint64, maxID+1)
	keepArc := func(src, dst graph.NodeID) bool { return live(src) && live(dst) }

	// Pass 1: count surviving out-edges per source.
	var total uint64
	var anyHandles bool
	for id := uint64(0); id < maxID; id++ {
		// The present arm calls LoadEntryH DIRECTLY. Routing both arms through
		// one accessor that takes the instant reads better but costs the build
		// 13.94% (measured, benchstat n=6): the common call stops being inlined.
		var nb []graph.NodeID
		var h []uint64
		if at.Versioned {
			v := adj.EntryViewAsOf(graph.NodeID(id), at.StartTS, at.TxID)
			nb, h = v.Neighbours, v.Handles
		} else {
			nb, _, h = adj.LoadEntryH(graph.NodeID(id))
		}
		vertices[id] = total
		// An id with no adjacency entry contributes no arc and no handle
		// whatever live answers, so the predicate is not asked. This keeps the
		// build's predicate calls proportional to the POPULATED ids rather
		// than to MaxNodeID: after crash restarts the id space of an 80-node
		// graph spans 33,536 ids (unused reservation blocks become holes), and
		// one predicate call per hole dominated the build (rmp #3151). The
		// h == nil half keeps the handle-column decision below byte-identical
		// for a live source whose entry holds an empty, non-nil handle slice.
		if len(nb) == 0 && h == nil {
			continue
		}
		if !live(graph.NodeID(id)) {
			continue // tombstoned source contributes no arcs
		}
		for _, dst := range nb {
			if live(dst) {
				total++
			}
		}
		if h != nil {
			anyHandles = true
		}
	}
	vertices[maxID] = total

	edges := make([]graph.NodeID, total)
	var weights []W
	if hasWeights[W]() && !adj.Weightless() {
		weights = make([]W, total)
	}
	var handles []uint64
	if anyHandles {
		handles = make([]uint64, total)
	}

	// Pass 2: write surviving out-edges element-by-element so the parallel
	// weights/handles columns stay arc-aligned after filtering.
	for id := uint64(0); id < maxID; id++ {
		// A source pass one counted no surviving arc for writes nothing here,
		// so neither its entry nor its liveness is read again (rmp #3151).
		// For a snapshot build the entry is immutable, so this is exact; for a
		// present build it also stops a source that GREW between the passes
		// from writing into the next source's slots.
		if vertices[id] == vertices[id+1] {
			continue
		}
		if !live(graph.NodeID(id)) {
			continue
		}
		var nb []graph.NodeID
		var ws []W
		var h []uint64
		if at.Versioned {
			v := adj.EntryViewAsOf(graph.NodeID(id), at.StartTS, at.TxID)
			nb, ws, h = v.Neighbours, v.Weights, v.Handles
		} else {
			nb, ws, h = adj.LoadEntryH(graph.NodeID(id))
		}
		pos := vertices[id]
		for j, dst := range nb {
			if !keepArc(graph.NodeID(id), dst) {
				continue
			}
			if pos >= total {
				// The adjacency GREW between pass one, which counted the arcs,
				// and pass two, which writes them.
				//
				// Reachable ONLY on a present read (at.Versioned false) without
				// the visibility barrier, because nothing then excludes a
				// writer between the passes. It is unreachable for a snapshot
				// build: the entry visible at a fixed startTS is immutable and
				// horizon-pinned, so both passes resolve the same entry for
				// every node. In-tree, the remaining exposure is the plan
				// RENDERING path, which reads the present and holds nothing.
				//
				// Stopping is the only sound response: the surplus arcs belong
				// to a graph this CSR does not claim to describe, and its
				// vertices array has no room for them. Writing them would
				// panic — "index out of range [5] with length 5", intermittent,
				// in TestCSRPairCache_ConcurrentQueriesAgree (rmp #2290).
				OrderRuns(vertices, edges, weights, handles)
				return &CSR[W]{
					vertices: vertices,
					edges:    edges,
					weights:  weights,
					handles:  handles,
					order:    uint64(adj.Order()),
					size:     total,
				}
			}
			edges[pos] = dst
			if weights != nil {
				weights[pos] = ws[j]
			}
			if handles != nil && h != nil {
				handles[pos] = h[j]
			}
			pos++
		}
	}

	// Pass 3: order each surviving source's run by (destination, handle). The
	// liveness filter above is per-arc, and a permutation commutes with a
	// per-arc predicate, so ordering after filtering yields exactly the same
	// arcs as ordering before it would — and the raw and live paths therefore
	// agree, which TestBuildLive_NilFilterMatchesRaw_1790 checks WITHOUT
	// sorting and so would catch if only one path ordered.
	OrderRuns(vertices, edges, weights, handles)

	return &CSR[W]{
		vertices: vertices,
		edges:    edges,
		weights:  weights,
		handles:  handles,
		order:    uint64(adj.Order()),
		size:     total,
	}
}

func buildFromAdjListRaw[N comparable, W any](adj *adjlist.AdjList[N, W], at adjlist.At) *CSR[W] {
	return buildFromAdjListRawPoll(adj, at, nil)
}

// buildFromAdjListRawPoll is [buildFromAdjListRaw] stopping early when done is
// closed: it polls done every [buildPollEvery] ids of each pass and between
// passes, and returns nil once it is closed. A nil done never stops the build.
func buildFromAdjListRawPoll[N comparable, W any](adj *adjlist.AdjList[N, W], at adjlist.At, done <-chan struct{}) *CSR[W] {
	maxID := uint64(adj.MaxNodeID())
	if maxID == 0 {
		return &CSR[W]{
			vertices: []uint64{0},
		}
	}

	vertices := make([]uint64, maxID+1)

	// Pass 1: count out-edges per source. Also accumulates total
	// edge count so the edges slice can be allocated exactly once, and
	// detects whether the source adjacency carries per-slot stable edge
	// handles so the handle column is allocated only when needed (lazy /
	// opt-in, mirroring the hasWeights gate below). A non-multigraph
	// graph that never called AddEdgeH carries no handles, so its CSR
	// never pays for the extra column and the read path falls back to
	// its prior positional behaviour.
	var total uint64
	var anyHandles bool
	for id := uint64(0); id < maxID; id++ {
		if id&(buildPollEvery-1) == 0 && cancelled(done) {
			return nil
		}
		// The present arm calls LoadEntryH DIRECTLY. Routing both arms through
		// one accessor that takes the instant reads better but costs the build
		// 13.94% (measured, benchstat n=6): the common call stops being inlined.
		var nb []graph.NodeID
		var h []uint64
		if at.Versioned {
			v := adj.EntryViewAsOf(graph.NodeID(id), at.StartTS, at.TxID)
			nb, h = v.Neighbours, v.Handles
		} else {
			nb, _, h = adj.LoadEntryH(graph.NodeID(id))
		}
		count := uint64(len(nb))
		vertices[id] = total
		total += count
		if h != nil {
			anyHandles = true
		}
	}
	vertices[maxID] = total

	edges := make([]graph.NodeID, total)
	var weights []W
	// Allocate the weights array only when the source genuinely carries
	// weights: the weight type W must carry a payload (hasWeights[W](), a
	// compile-time gate that excludes struct{}) AND the source adjacency must
	// not be in weightless mode (adj.Weightless(), a runtime gate the caller
	// opts into to drop the per-edge weight column on an unweighted property
	// graph). The two conditions are independent — a non-empty W can be paired
	// with a deliberately weightless graph — so both must hold. A weightless
	// source therefore yields a nil-weights CSR, which NeighboursByID renders
	// as the zero W and the snapshot writer persists with hasWeights=0.
	if hasWeights[W]() && !adj.Weightless() {
		weights = make([]W, total)
	}
	var handles []uint64
	if anyHandles {
		handles = make([]uint64, total)
	}

	// Pass 2: write out-edges. Two passes avoid the O(V) cost of a
	// follow-up shift to compute offsets from edge writes.
	for id := uint64(0); id < maxID; id++ {
		if id&(buildPollEvery-1) == 0 && cancelled(done) {
			return nil
		}
		// Skip, from the offsets pass one wrote, every id with no arc before
		// loading its entry: on a sparse id space most ids are holes, and a
		// second load per hole is pure waste (rmp #3151).
		if vertices[id] == vertices[id+1] {
			continue
		}
		var nb []graph.NodeID
		var ws []W
		var h []uint64
		if at.Versioned {
			v := adj.EntryViewAsOf(graph.NodeID(id), at.StartTS, at.TxID)
			nb, ws, h = v.Neighbours, v.Weights, v.Handles
		} else {
			nb, ws, h = adj.LoadEntryH(graph.NodeID(id))
		}
		start := vertices[id]
		copy(edges[start:], nb)
		if weights != nil {
			copy(weights[start:], ws)
		}
		if handles != nil {
			// h may be nil for a source whose edges predate the first
			// AddEdgeH on this graph; copy leaves those slots at 0 (the
			// "no handle" sentinel), keeping the column slot-aligned.
			copy(handles[start:], h)
		}
	}

	if cancelled(done) {
		return nil
	}
	// Pass 3: order each source's run by the total key (destination, handle),
	// permuting the parallel columns identically. See order.go for why this is
	// unconditional and why the sort must be stable.
	OrderRuns(vertices, edges, weights, handles)

	return &CSR[W]{
		vertices: vertices,
		edges:    edges,
		weights:  weights,
		handles:  handles,
		order:    uint64(adj.Order()),
		size:     total,
	}
}

// FromArrays assembles a CSR directly from caller-supplied, already
// final-sized adjacency arrays, bypassing [BuildFromAdjList] and its
// source [adjlist.AdjList]. It is the building block for high-throughput
// loaders (see store/bulk) that compute the offsets, flat edge array, and
// parallel weights in a single counting-sort pass and would otherwise pay
// for an intermediate mutable adjacency list.
//
// The arguments map one-to-one onto the fields [BuildFromAdjList]
// produces, and the caller is responsible for supplying values that are
// already consistent with that builder's output:
//
//   - vertices is the length V+1 offsets array; vertices[id] is the start
//     of node id's out-neighbours and vertices[len-1] is the total edge
//     count. For an empty graph it is exactly []uint64{0}.
//   - edges is the flat out-neighbour array, length vertices[len-1],
//     grouped by source in ascending NodeID order. Within a source the order is
//     the caller's: FromArrays does NOT order the runs, because it is the
//     zero-copy path and carries no O(E) pass. A caller that needs the snapshot
//     to satisfy this package's within-source ordering invariant — which every
//     CSR from [BuildFromAdjList], [BuildFromAdjListLive] and [CSR.BuildReverse]
//     does satisfy, and which the query executor's O(log d) probes rely on —
//     must call [OrderRuns] on its arrays first. store/bulk's counting-sort
//     build does exactly that, and its byte-identity contract with
//     BuildFromAdjList depends on it.
//   - weights is parallel to edges, or nil for an unweighted/weightless
//     snapshot (rendered as the zero W by [CSR.NeighboursByID]).
//   - order is the number of distinct nodes; size is the number of edges
//     (it must equal vertices[len-1]).
//
// FromArrays does not copy: it retains the supplied slices, which must
// therefore be treated as immutable from the call onward, exactly like a
// CSR returned by [BuildFromAdjList]. The handle column is always nil;
// loaders that need stable per-slot edge handles must use the adjacency
// path. The function performs no validation beyond what the type system
// enforces — it is the zero-copy bulk-load fast path and intentionally
// carries no O(E) scan. Supplying inconsistent arrays yields a malformed
// snapshot whose later traversal panics with a raw out-of-range index.
// A caller that does not fully trust its inputs should call [CSR.Validate]
// once after construction to obtain a typed [ErrMalformedCSR] at the
// boundary instead.
func FromArrays[W any](vertices []uint64, edges []graph.NodeID, weights []W, order, size uint64) *CSR[W] {
	return &CSR[W]{
		vertices: vertices,
		edges:    edges,
		weights:  weights,
		order:    order,
		size:     size,
	}
}

// ErrMalformedCSR is returned (wrapped) by [CSR.Validate] when the snapshot's
// backing arrays are internally inconsistent — for example an out-of-range
// destination NodeID or a non-monotonic offsets array. It signals a caller
// contract violation at the [FromArrays] boundary, not a runtime fault.
var ErrMalformedCSR = errors.New("csr: malformed snapshot")

// Validate checks that the snapshot's backing arrays are internally
// consistent and returns a wrapped [ErrMalformedCSR] describing the first
// violation, or nil when the snapshot is well-formed. It is the opt-in
// boundary check for callers of [FromArrays] that pass untrusted arrays;
// snapshots produced by [BuildFromAdjList] / [BuildReverse] are always
// well-formed and need not be validated.
//
// Validate deliberately does NOT check the within-source ordering invariant.
// [FromArrays] legitimately admits unordered runs (see its contract), so a
// failure here would reject well-formed input; and the invariant is a property
// of a run's order rather than of the arrays' structural consistency, which is
// what "malformed" means. Use [CSR.RunsOrdered] to assert ordering.
//
// Validate is O(order + size). It does not allocate and never panics.
func (c *CSR[W]) Validate() error {
	if len(c.vertices) == 0 {
		return fmt.Errorf("%w: vertices offsets array is empty (must be at least []uint64{0})", ErrMalformedCSR)
	}
	last := len(c.vertices) - 1
	if uint64(len(c.edges)) != c.vertices[last] {
		return fmt.Errorf("%w: vertices[%d]=%d does not equal len(edges)=%d", ErrMalformedCSR, last, c.vertices[last], len(c.edges))
	}
	for i := 1; i < len(c.vertices); i++ {
		if c.vertices[i] < c.vertices[i-1] {
			return fmt.Errorf("%w: offsets not monotonic non-decreasing at vertices[%d]=%d < vertices[%d]=%d", ErrMalformedCSR, i, c.vertices[i], i-1, c.vertices[i-1])
		}
	}
	if c.weights != nil && len(c.weights) != len(c.edges) {
		return fmt.Errorf("%w: len(weights)=%d does not equal len(edges)=%d", ErrMalformedCSR, len(c.weights), len(c.edges))
	}
	maxNode := uint64(last) // valid destination NodeIDs are in [0, last)
	for k, dst := range c.edges {
		if uint64(dst) >= maxNode {
			return fmt.Errorf("%w: edges[%d]=%d is out of range for a snapshot of %d nodes", ErrMalformedCSR, k, dst, maxNode)
		}
	}
	return nil
}

// hasWeights returns true unless W is the empty struct, in which case
// the weights array carries no information and can be omitted to
// save memory and allocation time.
func hasWeights[W any]() bool {
	var zero W
	if _, ok := any(zero).(struct{}); ok {
		return false
	}
	return true
}

// Order returns the number of distinct nodes in the snapshot.
func (c *CSR[W]) Order() uint64 { return c.order }

// Size returns the number of edges in the snapshot.
func (c *CSR[W]) Size() uint64 { return c.size }

// MaxNodeID returns the smallest NodeID strictly greater than every
// NodeID used as a source in the snapshot. The vertices offsets array
// has length MaxNodeID()+1.
func (c *CSR[W]) MaxNodeID() graph.NodeID {
	if len(c.vertices) == 0 {
		return 0
	}
	return graph.NodeID(len(c.vertices) - 1)
}

// NeighboursByID returns an iterator over the out-neighbours of src
// and the weight (if any) of each connecting edge. The iterator is
// backed by a slice owned by the CSR.
//
// Allocation contract: the returned iter.Seq2 is allocation-free
// when used as a direct range expression at the call site
// ("for x, y := range g.NeighboursByID(src) { }"); the Go compiler
// inlines the closure in that case. Storing the iterator in a
// variable or passing it across function boundaries triggers
// closure heap-escape and one allocation per call. Hot paths in
// search/ deliberately bypass this method and read VerticesSlice()
// / EdgesSlice() directly to keep the inner loop allocation-free
// regardless of compiler decisions.
//
// If src is outside the snapshot's NodeID range the iterator yields
// no values. The zero value of W is yielded for unweighted snapshots.
func (c *CSR[W]) NeighboursByID(src graph.NodeID) iter.Seq2[graph.NodeID, W] {
	return func(yield func(graph.NodeID, W) bool) {
		id := uint64(src)
		if id+1 >= uint64(len(c.vertices)) {
			return
		}
		start := c.vertices[id]
		end := c.vertices[id+1]
		var zero W
		for i := start; i < end; i++ {
			w := zero
			if c.weights != nil {
				w = c.weights[i]
			}
			if !yield(c.edges[i], w) {
				return
			}
		}
	}
}

// EdgesSlice returns the underlying edges array. The slice must be
// treated as immutable; callers that mutate it break the snapshot's
// contract and any concurrent readers.
func (c *CSR[W]) EdgesSlice() []graph.NodeID { return c.edges }

// VerticesSlice returns the underlying offsets array. The slice must
// be treated as immutable.
func (c *CSR[W]) VerticesSlice() []uint64 { return c.vertices }

// WeightsSlice returns the underlying weights array, or nil if the
// snapshot is unweighted. The slice must be treated as immutable.
func (c *CSR[W]) WeightsSlice() []W { return c.weights }

// HandlesSlice returns the underlying stable-edge-handle array, or nil
// when the source graph carried no per-slot handles (a simple graph that
// never used [adjlist.AdjList.AddEdgeH]). When non-nil the slice is the
// same length as [CSR.EdgesSlice] and aligns slot-for-slot with it:
// handles[pos] is the stable handle of the edge stored at edges[pos]. The
// slice must be treated as immutable.
//
// A nil return is the read path's signal to fall back to its prior
// positional per-instance inference, so callers must nil-check before
// indexing.
func (c *CSR[W]) HandlesSlice() []uint64 { return c.handles }

// LiveMask returns a NodeID-indexed bitmap of length MaxNodeID() where
// mask[i] is true iff NodeID i participates in at least one edge as
// source or destination.
//
// On graphs constructed via a sharded Mapper, the NodeID space is
// sparse: MaxNodeID() rounds up to multiples driven by the shard
// count, so many indices are ghost slots with no incident edge.
// Algorithms that iterate the full [0, MaxNodeID()) range and treat
// every slot as a real vertex must filter through LiveMask to avoid
// O(MaxNodeID()) blow-up on small graphs.
//
// Complexity: O(V + E). The returned slice is freshly allocated; the
// CSR's own state is not retained or cached.
func (c *CSR[W]) LiveMask() []bool {
	maxID := uint64(c.MaxNodeID())
	if maxID == 0 {
		return nil
	}
	mask := make([]bool, maxID)
	for from := uint64(0); from < maxID; from++ {
		start := c.vertices[from]
		end := c.vertices[from+1]
		if end > start {
			mask[from] = true
			for k := start; k < end; k++ {
				mask[uint64(c.edges[k])] = true
			}
		}
	}
	return mask
}

// LiveNodes returns the sorted slice of NodeIDs with at least one
// incident edge. The companion to [CSR.LiveMask] when callers need a
// compact enumeration rather than a bitmap.
//
// Complexity: O(V + E). The returned slice is freshly allocated.
func (c *CSR[W]) LiveNodes() []graph.NodeID {
	mask := c.LiveMask()
	if len(mask) == 0 {
		return nil
	}
	out := make([]graph.NodeID, 0, len(mask))
	for i, ok := range mask {
		if ok {
			out = append(out, graph.NodeID(i))
		}
	}
	return out
}

// LiveCount returns the number of NodeIDs with at least one incident
// edge. Equivalent to len(c.LiveNodes()) but cheaper when the caller
// only needs the cardinality.
//
// Complexity: O(V + E).
func (c *CSR[W]) LiveCount() int {
	mask := c.LiveMask()
	var n int
	for _, ok := range mask {
		if ok {
			n++
		}
	}
	return n
}

// BuildReverse returns a fresh CSR representing the same vertex set
// as c but with every edge (u, v) replaced by its reverse (v, u).
// Weights are carried over unchanged.
//
// The reverse CSR is the canonical adjacency for in-edge enumeration:
// it pairs with the forward CSR to support algorithms that require
// both directions (bidirectional Dijkstra, weakly-connected
// components, semi-external in-degree queries). On a symmetric CSR
// (for example one returned by [CSR.BuildSymmetric]) the reverse is
// identical to c, column by column.
//
// When c is symmetric by construction ([CSR.KnownSymmetric] reports true)
// BuildReverse returns c itself: O(1), no allocation. Both are immutable
// snapshots, so sharing is safe under the CSR's concurrent-read contract.
//
// Complexity otherwise: O(V + E) time, O(V + E) memory, and the returned
// CSR shares no memory with c.
func (c *CSR[W]) BuildReverse() *CSR[W] {
	if c.symmetric {
		return c
	}
	rv, _ := c.buildReverse(nil) // a nil reservation never refuses, so the error is always nil
	return rv
}

// buildReverse is the body of [CSR.BuildReverse] and [CSR.BuildReverseBudget]
// for a CSR that is not known to be symmetric. Every array is charged to r
// before it is allocated; a nil r charges nothing and never fails, which is the
// unbudgeted path. On error nothing is returned and r keeps what it reserved:
// the caller releases it.
func (c *CSR[W]) buildReverse(r *reservation) (*CSR[W], error) {
	maxID := uint64(c.MaxNodeID())
	if maxID == 0 {
		if err := r.reserveArray(1, sizeU64); err != nil {
			return nil, err
		}
		return &CSR[W]{vertices: []uint64{0}}, nil
	}
	// The offsets array is the ONLY NodeID-indexed allocation: the in-degree
	// counts and the scatter cursors live in it too. A separate inDeg and
	// cursor array each cost another MaxNodeID-sized large object, and on a
	// sparse id space (33,536 ids for 80 nodes after crash restarts) those
	// large allocations were the build's dominant cost, through the
	// runtime's madvise on fresh spans (rmp #3151, CPU and heap profiles of
	// internal/sim).
	//
	// Pass 1: count incoming edges per destination into revVerts[v].
	if err := r.reserveArray(maxID+1, sizeU64); err != nil {
		return nil, err
	}
	revVerts := make([]uint64, maxID+1)
	for u := uint64(0); u+1 < uint64(len(c.vertices)); u++ {
		for k := c.vertices[u]; k < c.vertices[u+1]; k++ {
			revVerts[c.edges[k]]++
		}
	}
	// Fail-stop on a destination out of range, at O(1) cost. A destination
	// above maxID already panics on the index bound above; one EQUAL to
	// maxID lands in revVerts[maxID], which holds no count and is overwritten
	// with the total below, so without this check the snapshot would come out
	// silently wrong. Only a malformed [FromArrays] input can reach it
	// (rmp #3151).
	if revVerts[maxID] != 0 {
		panic("csr: BuildReverse: edge destination out of range")
	}
	// Inclusive prefix sum: revVerts[v] becomes the END of v's run. Every
	// destination is below maxID, so revVerts[maxID] holds no count and is
	// set to the total.
	for i := uint64(1); i < maxID; i++ {
		revVerts[i] += revVerts[i-1]
	}
	totalEdges := revVerts[maxID-1]
	revVerts[maxID] = totalEdges
	if err := r.reserveColumns(totalEdges, c.weights != nil, c.handles != nil, sizeOf[W]()); err != nil {
		return nil, err
	}
	revEdges := make([]graph.NodeID, totalEdges)
	var revWeights []W
	if c.weights != nil {
		revWeights = make([]W, totalEdges)
	}
	var revHandles []uint64
	if c.handles != nil {
		revHandles = make([]uint64, totalEdges)
	}
	// Pass 2: scatter edges into their reversed slots. The stable handle
	// travels with its edge: the reverse slot for edge (u, v) carries the
	// same handle as the forward slot, so a logical edge keeps one
	// identity across both adjacency directions.
	//
	// The scatter runs BACKWARDS (sources descending, each run from its end)
	// and decrements revVerts[v] before each write, so every run fills from
	// its end towards its start: the result is the same layout a forward
	// scatter produces (runs ordered by source, then by forward position),
	// and each revVerts[v] finishes at the START of v's run, which is the
	// offset the CSR needs — no cursor array and no shift pass (rmp #3151).
	for u := uint64(len(c.vertices)) - 1; u > 0; u-- {
		src := u - 1
		for k := c.vertices[u]; k > c.vertices[src]; k-- {
			v := c.edges[k-1]
			revVerts[v]--
			pos := revVerts[v]
			revEdges[pos] = graph.NodeID(src)
			if revWeights != nil {
				revWeights[pos] = c.weights[k-1]
			}
			if revHandles != nil {
				revHandles[pos] = c.handles[k-1]
			}
		}
	}
	return &CSR[W]{
		vertices: revVerts,
		edges:    revEdges,
		weights:  revWeights,
		handles:  revHandles,
		order:    c.order,
		size:     c.size,
	}, nil
}

// BuildSymmetric returns a fresh symmetric CSR: the undirected view of c,
// read as a directed graph. It is the in-memory projection through which an
// undirected algorithm (spanning trees, biconnected components, community
// detection, Euler circuits, triangle counting) consumes a directed snapshot,
// in place of a storage-level undirected mode.
//
// Every arc of c is read as one relationship, and the projection follows these
// rules:
//
//   - A non-loop arc (u, v) yields two arcs, (u, v) and its mirror (v, u).
//   - A self-loop (u, u) is kept ONCE, not mirrored.
//   - The mirror carries the SAME weight and the SAME stable handle as its
//     original, so one relationship keeps one identity in both directions.
//   - Arcs are never merged. Parallel arcs (u, v) stay distinct relationships,
//     and so do the arcs of a reciprocal pair (u, v) + (v, u): each yields its
//     own two arcs, so u's run holds v twice.
//
// These rules are those of an undirected multigraph: each non-loop
// relationship is reachable from both endpoints with one weight and one
// handle, a self-loop is reachable once, and nothing is merged. A reciprocal
// pair is kept as two relationships, since a directed graph holds two distinct
// relationships there and merging them would lose one's identity and weight.
//
// The weights and handles columns are carried when c has them and stay nil
// when it does not. The CSR holds no other per-arc column. Every run of the
// result is ordered by the total key (destination, handle), as [OrderRuns]
// defines, whether or not the runs of c were; slots that tie on that key
// keep the order of an ascending scan of c. Order is carried over unchanged;
// Size is the arc count of the result: twice the non-loop arcs of c plus its
// self-loops.
//
// c must be well-formed ([CSR.Validate] returns nil) and is read as directed:
// calling BuildSymmetric on a snapshot that is already symmetric doubles every
// non-loop relationship. Every result is marked symmetric by construction:
// [CSR.KnownSymmetric] and [CSR.IsSymmetric] return true in O(1), and
// [CSR.BuildReverse] returns the result itself instead of copying it.
//
// Concurrency: BuildSymmetric only reads c, so it is safe to call
// concurrently with any other reader of c, including other BuildSymmetric
// calls. The returned CSR shares no memory with c and is immutable, with the
// same concurrent-read contract as [CSR].
//
// Complexity: O(V + E log d) time, where d is the longest run (O(V + E) when
// no run exceeds the insertion-sort cutoff of [OrderRuns]). Memory is the
// result's own O(V + E) arrays, each allocated once at its exact final size,
// plus at most one [OrderRuns] scratch buffer per column. No allocation is
// made per arc.
func (c *CSR[W]) BuildSymmetric() *CSR[W] {
	s, _ := c.buildSymmetric(nil) // a nil reservation never refuses, so the error is always nil
	return s
}

// buildSymmetric is the body of [CSR.BuildSymmetric] and
// [CSR.BuildSymmetricBudget]. Every array, the [OrderRuns] scratch included, is
// charged to r before it is allocated; a nil r charges nothing and never fails,
// which is the unbudgeted path. On error nothing is returned and r keeps what it
// reserved: the caller releases it.
func (c *CSR[W]) buildSymmetric(r *reservation) (*CSR[W], error) {
	if len(c.vertices) < 2 {
		if err := r.reserveArray(1, sizeU64); err != nil {
			return nil, err
		}
		return &CSR[W]{vertices: []uint64{0}, order: c.order, symmetric: true}, nil
	}
	maxID := uint64(len(c.vertices) - 1)

	// Pass 1: count each node's symmetric degree into verts[x], then turn the
	// counts into inclusive prefix sums, so verts[x] is the END of x's run.
	if err := r.reserveArray(maxID+1, sizeU64); err != nil {
		return nil, err
	}
	verts := make([]uint64, maxID+1)
	for u := range maxID {
		for k := c.vertices[u]; k < c.vertices[u+1]; k++ {
			verts[u]++
			if v := uint64(c.edges[k]); v != u {
				verts[v]++
			}
		}
	}
	for x := uint64(1); x < maxID; x++ {
		verts[x] += verts[x-1]
	}
	total := verts[maxID-1]
	verts[maxID] = total

	if err := r.reserveColumns(total, c.weights != nil, c.handles != nil, sizeOf[W]()); err != nil {
		return nil, err
	}
	edges := make([]graph.NodeID, total)
	var weights []W
	if c.weights != nil {
		weights = make([]W, total)
	}
	var handles []uint64
	if c.handles != nil {
		handles = make([]uint64, total)
	}

	// Pass 2: scatter by decrementing each run's end cursor. Walking c
	// backwards — sources, their arcs, and each arc's two emissions in reverse —
	// fills every run in the order an ascending scan emitting (forward, mirror)
	// would, and leaves verts[x] at the START of x's run, which is the offsets
	// array, with no separate cursor array.
	emit := func(src, dst graph.NodeID, k uint64) {
		pos := verts[src] - 1
		verts[src] = pos
		edges[pos] = dst
		if weights != nil {
			weights[pos] = c.weights[k]
		}
		if handles != nil {
			handles[pos] = c.handles[k]
		}
	}
	for u := maxID; u > 0; u-- {
		src := graph.NodeID(u - 1)
		for k := c.vertices[u]; k > c.vertices[u-1]; k-- {
			dst := c.edges[k-1]
			if dst != src {
				emit(dst, src, k-1)
			}
			emit(src, dst, k-1)
		}
	}

	// Pass 3: order each run by (destination, handle), the invariant every CSR
	// this package builds carries. See order.go.
	if err := orderRuns(verts, edges, weights, handles, r); err != nil {
		return nil, err
	}

	return &CSR[W]{
		vertices:  verts,
		edges:     edges,
		weights:   weights,
		handles:   handles,
		order:     c.order,
		size:      total,
		symmetric: true,
	}, nil
}

// KnownSymmetric reports, in O(1), whether c is symmetric by construction:
// true exactly when c was returned by [CSR.BuildSymmetric] or
// [BuildSymmetricFromAdjList]. false does not
// mean c is asymmetric: a CSR built any other way may still be symmetric, and
// [CSR.IsSymmetric] decides that.
//
// Consumers that need the in-edges of c use it to read c itself as its own
// transpose instead of building one.
func (c *CSR[W]) KnownSymmetric() bool { return c.symmetric }

// IsSymmetric reports whether the CSR is symmetric — that is, whether
// every directed edge (u, v) has a matching reverse edge (v, u). A
// symmetric CSR is the canonical representation of an undirected
// graph; [CSR.BuildSymmetric] builds one from any CSR.
//
// Algorithms that conceptually operate on undirected graphs ([BiBFS],
// connected components, undirected Eulerian circuits) use this check
// to reject directed input early with a typed error rather than
// returning silently-wrong results.
//
// Complexity: O(1) when c is symmetric by construction
// ([CSR.KnownSymmetric]); otherwise O(V + E) time, O(E) space (hash set of
// edge pairs).
func (c *CSR[W]) IsSymmetric() bool {
	if c.symmetric {
		return true
	}
	verts := c.vertices
	edges := c.edges
	set := make(map[[2]graph.NodeID]struct{}, len(edges))
	for u := uint64(0); u+1 < uint64(len(verts)); u++ {
		for k := verts[u]; k < verts[u+1]; k++ {
			v := edges[k]
			set[[2]graph.NodeID{graph.NodeID(u), v}] = struct{}{}
		}
	}
	for pair := range set {
		if _, ok := set[[2]graph.NodeID{pair[1], pair[0]}]; !ok {
			return false
		}
	}
	return true
}
