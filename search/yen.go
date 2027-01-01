package search

import (
	"context"
	"sort"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// YenPath is one shortest path produced by [YenKShortest].
//
// Concurrency: YenPath values are freshly allocated per call and
// safe for concurrent reads.
type YenPath[W Weight] struct {
	Cost  W
	Nodes []graph.NodeID
}

// YenKShortest computes up to k loopless shortest paths from src to
// dst on c using Yen's algorithm (1971). Returns paths sorted by
// total cost ascending; an empty slice when src cannot reach dst, an
// endpoint outside the id space of c included.
//
// # Multigraph semantics
//
// YenKShortest enumerates NODE-SIMPLE paths: parallel relationships between the
// same ordered node pair collapse to their minimum-weight edge, so a path is
// identified by its node sequence. On a multigraph it therefore returns FEWER
// paths than [KShortestPathsLoopless], which enumerates EDGE-DISTINCT paths
// (one per parallel relationship, so two results may share a node sequence with
// different costs). Choose YenKShortest when you want k distinct node
// sequences; choose KShortestPathsLoopless when parallel edges are themselves
// distinct routes (rmp #1967).
//
// For floating-point Weight types it validates that no edge weight
// is NaN or +/-Inf and returns nil through the simple entry (and
// [ErrInvalidInput] through the Ctx variant) otherwise; integer
// Weight types skip that pass.
//
// A negative edge weight met by the search makes the simple entry
// return an empty result, indistinguishable from "dst unreachable";
// [YenKShortestCtx] returns [ErrNegativeWeight] in that case.
//
// # K bounds and memory growth
//
// The implementation runs at most k * (V + E) Dijkstra calls and is
// suitable for small-to-medium k. Practical guidance:
//
//   - k <= 16: free. Comfortable on any graph the rest of the
//     library handles.
//   - k <= 100: comfortable on graphs up to a few million edges.
//   - k <= 1000: feasible but candidate-heap memory scales with
//     the cumulative number of candidate paths considered. The
//     paths themselves are O(diameter) each, so the working set
//     grows as O(k * diameter) for the candidate heap plus the
//     reusable O(V) Dijkstra scratch.
//   - k >> 1000: prefer Eppstein's algorithm
//     (O(E + k log k) with implicit-path representation),
//     scheduled for a later task. Yen's spur-and-reroot pattern
//     compounds the per-iteration cost too quickly past this
//     point.
func YenKShortest[W Weight](c *csr.CSR[W], src, dst graph.NodeID, k int) []YenPath[W] {
	defer metrics.Time("search.YenKShortest").Stop()
	out, _ := YenKShortestCtx(context.Background(), c, src, dst, k)
	return out
}

// YenKShortestCtx is the context-aware variant of [YenKShortest].
// ctx.Err() is checked at every spur iteration AND inside each inner
// Dijkstra; on cancellation returns (nil, wrapped ctx.Err()).
//
// Memory: the implementation allocates one O(V) scratch set
// (dist/parent/found/visited/excluded) and one O(E) edge-index map
// at entry, then reuses them across all internal Dijkstra calls.
// The v1.0 implementation reallocated all of these per spur step.
//
// canonical Yen: NaN/Inf gate + initial Dijkstra + k-1 spur rounds + candidate sort
func YenKShortestCtx[W Weight](ctx context.Context, c *csr.CSR[W], src, dst graph.NodeID, k int) ([]YenPath[W], error) {
	defer metrics.Time("search.YenKShortestCtx").Stop()
	if k <= 0 {
		return nil, nil
	}
	// Float Weight types: NaN / +/-Inf in an edge weight silently
	// corrupts every inner Dijkstra relaxation. Fail fast at the
	// public boundary; integer W short-circuits in O(1).
	if anyFloatInvalid(c.WeightsSlice()) {
		metrics.IncCounter("search.YenKShortestCtx.errors", 1)
		return nil, ErrInvalidInput
	}

	maxID := uint64(c.MaxNodeID())
	if uint64(dst) >= maxID {
		return nil, nil // no path leads to an id c does not have
	}
	scr := newYenScratch[W](maxID)

	if err := DijkstraInto(ctx, c, src, scr.dist, scr.parent, scr.found); err != nil {
		metrics.IncCounter("search.YenKShortestCtx.errors", 1)
		return nil, err
	}
	if !scr.found[uint64(dst)] {
		return nil, nil
	}
	first := reconstructYenPath(scr.parent, src, dst)
	firstCost := scr.dist[uint64(dst)]
	result := []YenPath[W]{{Nodes: first, Cost: firstCost}}
	if k == 1 {
		return result, nil
	}

	weights := c.WeightsSlice()

	// Dedup paths by hashing the []NodeID directly instead of allocating a
	// string per candidate. A hash-with-full-slice-fallback set has the
	// same membership semantics as the string-keyed set it replaces (the
	// fallback compares whole node sequences on collision), so the k
	// returned paths and their order are unchanged.
	seen := newPathSet(k * 4)
	seen.add(first)

	type candRef struct {
		cost       W
		start, end int
	}
	// candArena holds every candidate path's nodes concatenated; each
	// candidate is identified by a (start, end) range into the arena.
	// The arena grows monotonically across the k-1 rounds, so previous
	// indices stay valid until the function returns.
	candArena := make([]graph.NodeID, 0, 128)
	candidates := make([]candRef, 0, 16)
	banned := make(map[edgeKey]struct{}, 16)

	for i := 1; i < k; i++ {
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.YenKShortestCtx.errors", 1)
			return nil, err
		}
		prevPath := result[i-1].Nodes
		// rootCost is the cost of rootPath = prevPath[:spurIdx+1], extended
		// by one hop per spur: the same hops summed in the same order as a
		// from-scratch sum over rootPath, so the value is bit-identical,
		// without the O(E) per-query (from, to) index it once needed
		// (rmp #2067).
		var rootCost W
		for spurIdx := 0; spurIdx < len(prevPath)-1; spurIdx++ {
			spurNode := prevPath[spurIdx]
			rootPath := prevPath[:spurIdx+1]
			if spurIdx > 0 {
				rootCost += minHopWeight(c, weights, prevPath[spurIdx-1], spurNode)
			}
			clear(banned)
			fillBannedEdges(banned, result, rootPath, spurIdx)
			cand, ok, spurErr := dijkstraAvoidingInto(ctx, c, spurNode, dst, banned, rootPath[:len(rootPath)-1], scr)
			if spurErr != nil {
				metrics.IncCounter("search.YenKShortestCtx.errors", 1)
				return nil, spurErr
			}
			if !ok {
				continue
			}
			fullPath := make([]graph.NodeID, 0, len(rootPath)-1+len(cand.Nodes))
			fullPath = append(fullPath, rootPath[:len(rootPath)-1]...)
			fullPath = append(fullPath, cand.Nodes...)
			// fullPath is a freshly-allocated, never-mutated slice; the set
			// retains it on insert, so storing it (not an arena range) keeps
			// the backing array stable for later collision comparisons.
			if !seen.add(fullPath) {
				continue
			}
			candStart := len(candArena)
			candArena = append(candArena, fullPath...)
			candidates = append(candidates, candRef{
				start: candStart,
				end:   len(candArena),
				cost:  rootCost + cand.Cost,
			})
		}
		if len(candidates) == 0 {
			break
		}
		sort.Slice(candidates, func(a, b int) bool { return candidates[a].cost < candidates[b].cost })
		// Promote the cheapest candidate to result by materialising
		// an owned NodeID slice (the arena may grow further on the
		// next round and invalidate the reference's backing pointer).
		best := candidates[0]
		nodes := make([]graph.NodeID, best.end-best.start)
		copy(nodes, candArena[best.start:best.end])
		// The promoted node sequence was already inserted (as fullPath)
		// when it became a candidate; re-adding it is a documented no-op
		// that mirrors the original code's defensive re-mark.
		seen.add(nodes)
		result = append(result, YenPath[W]{Nodes: nodes, Cost: best.cost})
		candidates = candidates[1:]
	}
	return result, nil
}

// pathSet is a set of node sequences ([]NodeID) used by Yen to deduplicate
// candidate paths. Membership is keyed by a 64-bit FNV-1a hash of the
// sequence with a full-slice-equality fallback on hash collision, giving
// it exactly the membership semantics of a map keyed by an injective
// string encoding of the sequence — but without allocating a string per
// query.
//
// The first sequence for each hash is stored by value in first (its slice
// header lives inline in the map bucket, so a unique path costs no
// per-key heap allocation beyond the map's own growth). The rare extra
// sequences that share a hash spill into overflow. Because a 64-bit
// FNV-1a collision over the few hundred distinct paths a Yen query
// generates is astronomically unlikely, overflow stays empty in practice.
type pathSet struct {
	first    map[uint64][]graph.NodeID
	overflow map[uint64][][]graph.NodeID
}

func newPathSet(sizeHint int) *pathSet {
	if sizeHint < 1 {
		sizeHint = 1
	}
	return &pathSet{first: make(map[uint64][]graph.NodeID, sizeHint)}
}

// add inserts nodes into the set, returning true if it was newly added
// and false if an element-wise-equal sequence was already present. The
// caller must not mutate nodes after a true return: the set retains the
// slice for subsequent collision comparisons.
func (s *pathSet) add(nodes []graph.NodeID) bool {
	h := hashNodes(nodes)
	first, ok := s.first[h]
	if !ok {
		s.first[h] = nodes
		return true
	}
	if nodesEqual(first, nodes) {
		return false
	}
	for _, existing := range s.overflow[h] {
		if nodesEqual(existing, nodes) {
			return false
		}
	}
	if s.overflow == nil {
		s.overflow = make(map[uint64][][]graph.NodeID, 1)
	}
	s.overflow[h] = append(s.overflow[h], nodes)
	return true
}

// hashNodes computes the FNV-1a 64-bit hash of a node sequence, streaming
// each NodeID as 8 little-endian bytes with no temporary allocation. The
// per-byte mixing matches the injective layout the prior string key used,
// so distinct sequences hash independently of NodeID magnitude.
func hashNodes(nodes []graph.NodeID) uint64 {
	const (
		fnvOffset uint64 = 14695981039346656037
		fnvPrime  uint64 = 1099511628211
	)
	h := fnvOffset
	for _, n := range nodes {
		v := uint64(n)
		for b := 0; b < 8; b++ {
			h ^= v & 0xff
			h *= fnvPrime
			v >>= 8
		}
	}
	return h
}

// nodesEqual reports whether two node sequences are element-wise identical.
func nodesEqual(a, b []graph.NodeID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// edgeKey identifies a directed edge by its endpoints.
type edgeKey struct{ from, to graph.NodeID }

// yenScratch holds the per-Yen-call ephemeral working storage. All
// slices have length c.MaxNodeID(); the heap and pathBuf are reused
// across every internal Dijkstra call.
type yenScratch[W Weight] struct {
	dist     []W
	parent   []graph.NodeID
	found    []bool
	visited  []bool
	excluded []bool
	heap     dijkHeap[W]
	pathBuf  []graph.NodeID
}

func newYenScratch[W Weight](maxID uint64) *yenScratch[W] {
	return &yenScratch[W]{
		dist:     make([]W, maxID),
		parent:   make([]graph.NodeID, maxID),
		found:    make([]bool, maxID),
		visited:  make([]bool, maxID),
		excluded: make([]bool, maxID),
		pathBuf:  make([]graph.NodeID, 0, 32),
	}
}

// fillBannedEdges adds to banned the (u, v) edges that any previously
// returned path uses at the current spurIdx — these are forbidden
// for the next deviation. banned is expected to have been cleared by
// the caller; this function never allocates.
func fillBannedEdges[W Weight](banned map[edgeKey]struct{}, paths []YenPath[W], rootPath []graph.NodeID, spurIdx int) {
	for _, p := range paths {
		if len(p.Nodes) <= spurIdx+1 {
			continue
		}
		match := true
		for i := 0; i <= spurIdx; i++ {
			if i >= len(p.Nodes) || p.Nodes[i] != rootPath[i] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		banned[edgeKey{from: p.Nodes[spurIdx], to: p.Nodes[spurIdx+1]}] = struct{}{}
	}
}

// dijkstraAvoidingInto runs point-to-point Dijkstra from spur to dst
// while skipping banned edges and excluded intermediate nodes, using
// the caller-provided scratch. On success it returns (path, true, nil).
// When dst is unreachable it returns (zero, false, nil). When ctx is
// cancelled it returns (zero, false, ctx.Err()). The Nodes slice of a
// successful path aliases scr.pathBuf (valid only until the next call);
// the caller must copy if the result needs to outlive the next spur
// iteration.
//
// canonical point-to-point Dijkstra with ban/exclude filters
func dijkstraAvoidingInto[W Weight](
	ctx context.Context,
	c *csr.CSR[W],
	spur, dst graph.NodeID,
	banned map[edgeKey]struct{},
	rootInterior []graph.NodeID,
	scr *yenScratch[W],
) (YenPath[W], bool, error) {
	var zeroPath YenPath[W]
	var zero W

	for i := range scr.dist {
		scr.dist[i] = zero
		scr.parent[i] = 0
		scr.found[i] = false
		scr.visited[i] = false
	}
	scr.heap.items = scr.heap.items[:0]
	for _, n := range rootInterior {
		scr.excluded[uint64(n)] = true
	}
	defer func() {
		for _, n := range rootInterior {
			scr.excluded[uint64(n)] = false
		}
	}()

	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	weights := c.WeightsSlice()

	scr.dist[uint64(spur)] = zero
	scr.found[uint64(spur)] = true
	scr.parent[uint64(spur)] = spur
	scr.heap.push(zero, spur)

	popCount := 0
	for scr.heap.len() > 0 {
		if popCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return zeroPath, false, err
			}
		}
		popCount++
		top := scr.heap.pop()
		if top.node == dst {
			break
		}
		if scr.visited[uint64(top.node)] {
			continue
		}
		scr.visited[uint64(top.node)] = true
		start := verts[uint64(top.node)]
		end := verts[uint64(top.node)+1]
		for k := start; k < end; k++ {
			nb := edges[k]
			if _, isBanned := banned[edgeKey{from: top.node, to: nb}]; isBanned {
				continue
			}
			if scr.excluded[uint64(nb)] {
				continue
			}
			var w W
			if weights != nil {
				w = weights[k]
			}
			cand := top.dist + w
			if !scr.found[uint64(nb)] || cand < scr.dist[uint64(nb)] {
				scr.dist[uint64(nb)] = cand
				scr.parent[uint64(nb)] = top.node
				scr.found[uint64(nb)] = true
				scr.heap.push(cand, nb)
			}
		}
	}
	if !scr.found[uint64(dst)] {
		return zeroPath, false, nil
	}
	length := 1
	for cur := dst; cur != spur; {
		cur = scr.parent[uint64(cur)]
		length++
	}
	if cap(scr.pathBuf) < length {
		scr.pathBuf = make([]graph.NodeID, length)
	} else {
		scr.pathBuf = scr.pathBuf[:length]
	}
	cur := dst
	for i := length - 1; i > 0; i-- {
		scr.pathBuf[i] = cur
		cur = scr.parent[uint64(cur)]
	}
	scr.pathBuf[0] = spur
	return YenPath[W]{Nodes: scr.pathBuf, Cost: scr.dist[uint64(dst)]}, true, nil
}

// reconstructYenPath walks parents from dst back to src to materialise
// a freshly-allocated path. Used only for the first (initial) shortest
// path; subsequent spurs go through scr.pathBuf via copy in the caller.
func reconstructYenPath(parent []graph.NodeID, src, dst graph.NodeID) []graph.NodeID {
	length := 1
	for cur := dst; cur != src; {
		cur = parent[uint64(cur)]
		length++
	}
	out := make([]graph.NodeID, length)
	cur := dst
	for i := length - 1; i > 0; i-- {
		out[i] = cur
		cur = parent[uint64(cur)]
	}
	out[0] = src
	return out
}

// minHopWeight returns the weight Yen charges for the hop from -> to of a
// path it has already found: the MINIMUM weight over the parallel from -> to
// edges, because both Yen Dijkstra passes (DijkstraInto and
// dijkstraAvoidingInto) always relax through the cheapest parallel edge
// (#1884: charging the first CSR occurrence instead over-reported a root
// path's cost and could return a wrong k-set on weighted multigraphs). A
// weightless CSR (weights == nil) charges 0, and a hop with no edge — which
// a found path cannot contain — charges 0. Cost: one scan of from's
// out-edges.
func minHopWeight[W Weight](c *csr.CSR[W], weights []W, from, to graph.NodeID) W {
	var best W
	if weights == nil {
		return best
	}
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	seen := false
	for k := verts[uint64(from)]; k < verts[uint64(from)+1]; k++ {
		if edges[k] == to && (!seen || weights[k] < best) {
			best = weights[k]
			seen = true
		}
	}
	return best
}

// YenKShortestSource is [YenKShortestCtx] over an [AdjacencySource]: up to k
// node-simple shortest paths from src to dst over s's out-arcs (Yen 1971),
// sorted by cost ascending, with the multigraph semantics of [YenKShortest]
// (parallel arcs collapse to their minimum weight). It returns nil when src
// cannot reach dst or either endpoint is absent from s.
//
// Weights are checked as they are relaxed: the first NaN or ±Inf weight met
// returns [ErrInvalidInput], the first negative one [ErrNegativeWeight].
//
// The Dijkstra working set (reused by every spur search), the banned-arc and
// excluded-node sets, and the candidate paths are charged to budget before
// they grow; a refusal returns an error wrapping memtrack.ErrPoolExhausted.
// Everything charged is released on return, the returned paths included: they
// are the caller's, bounded by k. A nil budget returns [ErrNoBudget]. ctx is
// checked at every spur and inside every spur search.
//
// Concurrency: YenKShortestSource owns s for its duration; the returned paths
// are freshly allocated.
func YenKShortestSource[W Weight](ctx context.Context, s AdjacencySource[W], src, dst graph.NodeID, k int,
	budget *memtrack.Account) ([]YenPath[W], error) {
	defer metrics.Time("search.YenKShortestSource").Stop()
	if budget == nil {
		return nil, ErrNoBudget
	}
	if k <= 0 {
		return nil, nil
	}
	r, err := newDijkSourceRun(s, budget)
	if err != nil {
		return nil, err
	}
	defer r.release()
	out, err := yenSourceCore(ctx, s, src, dst, k, r)
	if err != nil {
		metrics.IncCounter("search.YenKShortestSource.errors", 1)
		return nil, err
	}
	return out, nil
}

// yenSourceCore is the body of [YenKShortestSource]. The run's map budget also
// carries the banned, excluded and candidate state.
func yenSourceCore[W Weight](ctx context.Context, s AdjacencySource[W], src, dst graph.NodeID, k int,
	r *dijkSourceRun[W]) ([]YenPath[W], error) {
	for _, n := range [2]graph.NodeID{src, dst} {
		ok, err := s.Has(ctx, n)
		if err != nil || !ok {
			return nil, err
		}
	}
	if err := r.run(ctx, src, src, false, nil, nil); err != nil {
		return nil, err
	}
	if _, ok := r.m[dst]; !ok {
		return nil, nil
	}
	parent := func(e srcEntry[W]) graph.NodeID { return e.parent }
	first := pathFromParents(r.m, parent, src, dst)
	b := &r.mb
	if err := b.charge(int64(len(first)) * int64(unsafe.Sizeof(graph.NodeID(0)))); err != nil {
		return nil, err
	}
	result := []YenPath[W]{{Nodes: first, Cost: r.m[dst].dist}}
	if k == 1 {
		return result, nil
	}

	seen := newPathSet(k * 4)
	seen.add(first)
	type candidate struct {
		cost  W
		nodes []graph.NodeID
	}
	var candidates []candidate
	banned := make(map[edgeKey]struct{})
	excluded := make(map[graph.NodeID]struct{})
	var peakBanned, peakExcluded int
	unitBanned, unitExcluded := 2*int64(unsafe.Sizeof(edgeKey{})+1), mapUnit[struct{}]()
	nodeBytes := int64(unsafe.Sizeof(graph.NodeID(0)))
	// A candidate costs its node slice, its slot in candidates and its entry
	// in the dedup set.
	candOverhead := sliceUnit[candidate]() + mapUnit[[]graph.NodeID]()

	for i := 1; i < k; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prev := result[i-1].Nodes
		var rootCost W
		for spurIdx := 0; spurIdx < len(prev)-1; spurIdx++ {
			spur := prev[spurIdx]
			root := prev[:spurIdx+1]
			if spurIdx > 0 {
				w, err := minHopWeightSource(ctx, s, prev[spurIdx-1], spur)
				if err != nil {
					return nil, err
				}
				rootCost += w
			}
			clear(banned)
			for _, p := range result {
				if len(p.Nodes) > spurIdx+1 && nodesEqual(p.Nodes[:spurIdx+1], root) {
					if err := b.admit(len(banned)+1, &peakBanned, unitBanned); err != nil {
						return nil, err
					}
					banned[edgeKey{from: p.Nodes[spurIdx], to: p.Nodes[spurIdx+1]}] = struct{}{}
				}
			}
			clear(excluded)
			for _, n := range root[:len(root)-1] {
				if err := b.admit(len(excluded)+1, &peakExcluded, unitExcluded); err != nil {
					return nil, err
				}
				excluded[n] = struct{}{}
			}
			// The spur search's map lives in r.m; keep its charges across
			// spurs (cleared, not freed) by running on the same run.
			if err := r.run(ctx, spur, dst, true, banned, excluded); err != nil {
				return nil, err
			}
			dE, ok := r.m[dst]
			if !ok {
				continue
			}
			spurPath := pathFromParents(r.m, parent, spur, dst)
			full := make([]graph.NodeID, 0, len(root)-1+len(spurPath))
			full = append(full, root[:len(root)-1]...)
			full = append(full, spurPath...)
			if err := b.charge(int64(len(full))*nodeBytes + candOverhead); err != nil {
				return nil, err
			}
			if !seen.add(full) {
				b.uncharge(int64(len(full))*nodeBytes + candOverhead)
				continue
			}
			candidates = append(candidates, candidate{cost: rootCost + dE.dist, nodes: full})
		}
		if len(candidates) == 0 {
			break
		}
		sort.SliceStable(candidates, func(a, c int) bool { return candidates[a].cost < candidates[c].cost })
		best := candidates[0]
		result = append(result, YenPath[W]{Nodes: best.nodes, Cost: best.cost})
		candidates = candidates[1:]
	}
	return result, nil
}

// minHopWeightSource is [minHopWeight] over an [AdjacencySource]: the minimum
// weight over the parallel from → to arcs, 0 when there is none.
func minHopWeightSource[W Weight](ctx context.Context, s AdjacencySource[W], from, to graph.NodeID) (W, error) {
	var best W
	seen := false
	for a := range (nodeArcs[W]{s: s, ctx: ctx, node: from}).each {
		if a.To == to && (!seen || a.Weight < best) {
			best, seen = a.Weight, true
		}
	}
	return best, s.Err()
}
