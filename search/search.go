// Package search provides graph traversal and path-finding algorithms
// over the immutable [github.com/FlavioCFOliveira/GoGraph/graph/csr.CSR] read-only view.
//
// All algorithms operate in [graph.NodeID] space; callers wishing to
// work with the user-facing N values resolve them via the originating
// [graph.Mapper]. This keeps the hot path allocation-free and free of
// interface dispatch in the inner loops.
//
// # Concurrency
//
// The algorithms are read-only over their CSR input and are safe to
// invoke concurrently with each other on the same CSR. They are also
// safe to invoke concurrently with each other across different CSRs.
// They do not, on their own, hold any mutable state outside the local
// stack frame.
//
// # Allocation and pooling
//
// Working buffers (frontier queue, recursion stack, visited bitset)
// are pooled across calls via [sync.Pool], so a steady-state workload
// that traverses graphs of similar size reaches zero heap allocations
// per call after warm-up.
package search

import (
	"context"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// bfsState is the per-call working state of [BFS]. The wavefront
// design keeps memory bounded by the widest level instead of the
// whole reachable subgraph.
type bfsState struct {
	cur     []graph.NodeID
	next    []graph.NodeID
	visited []uint64
}

var bfsPool = sync.Pool{
	New: func() any { return &bfsState{} },
}

func acquireBFS(bitsetWords int) *bfsState {
	metrics.IncCounter("search.pool.bfs.get", 1)
	s, _ := bfsPool.Get().(*bfsState)
	if cap(s.visited) < bitsetWords {
		s.visited = make([]uint64, bitsetWords)
	} else {
		s.visited = s.visited[:bitsetWords]
		for i := range s.visited {
			s.visited[i] = 0
		}
	}
	s.cur = s.cur[:0]
	s.next = s.next[:0]
	return s
}

func releaseBFS(s *bfsState) { metrics.IncCounter("search.pool.bfs.put", 1); bfsPool.Put(s) }

// dfsState is the per-call working state of [DFS]. The stack holds
// (node, depth) pairs so the iterative form preserves the visitation
// order of the canonical recursive DFS.
type dfsState struct {
	stack   []frontierItem
	visited []uint64
}

type frontierItem struct {
	node  graph.NodeID
	depth int32
}

var dfsPool = sync.Pool{
	New: func() any { return &dfsState{} },
}

func acquireDFS(bitsetWords int) *dfsState {
	metrics.IncCounter("search.pool.dfs.get", 1)
	s, _ := dfsPool.Get().(*dfsState)
	if cap(s.visited) < bitsetWords {
		s.visited = make([]uint64, bitsetWords)
	} else {
		s.visited = s.visited[:bitsetWords]
		for i := range s.visited {
			s.visited[i] = 0
		}
	}
	s.stack = s.stack[:0]
	return s
}

func releaseDFS(s *dfsState) { metrics.IncCounter("search.pool.dfs.put", 1); dfsPool.Put(s) }

func setVisited(visited []uint64, id graph.NodeID) {
	visited[uint64(id)>>6] |= 1 << (uint64(id) & 63)
}

func isVisited(visited []uint64, id graph.NodeID) bool {
	return visited[uint64(id)>>6]&(1<<(uint64(id)&63)) != 0
}

func bitsetWordsFor(maxID graph.NodeID) int {
	return int((uint64(maxID) + 63) / 64)
}

// BFS performs breadth-first traversal of c starting at src. The visit
// callback is invoked for every reached node in non-decreasing depth
// order, with depth starting at 0 for src; returning false from visit
// terminates the traversal early. The traversal visits each node at
// most once.
//
// BFS is allocation-free on the hot path after the first call (working
// buffers are reused via [sync.Pool]). Memory consumption per call is
// bounded by O(maxFrontierWidth) instead of O(reachableSize) thanks
// to the wavefront design: the current level's nodes are consumed and
// the next level is built in a separate buffer; the two buffers swap
// per level.
func BFS[W any](c *csr.CSR[W], src graph.NodeID, visit func(node graph.NodeID, depth int) bool) {
	defer metrics.Time("search.BFS").Stop()
	_ = BFSCtx(context.Background(), c, src, visit)
}

// BFSCtx is the context-aware variant of [BFS]. ctx.Err() is checked
// once per BFS level; on cancellation the traversal returns the
// wrapped ctx.Err() without invoking visit on the partially-explored
// frontier.
func BFSCtx[W any](ctx context.Context, c *csr.CSR[W], src graph.NodeID, visit func(node graph.NodeID, depth int) bool) error {
	defer metrics.Time("search.BFSCtx").Stop()
	if uint64(src)+1 >= uint64(len(c.VerticesSlice())) {
		return nil
	}
	maxID := c.MaxNodeID()
	st := acquireBFS(bitsetWordsFor(maxID))
	defer releaseBFS(st)

	verts := c.VerticesSlice()
	edges := c.EdgesSlice()

	setVisited(st.visited, src)
	st.cur = append(st.cur, src)
	depth := 0
	for len(st.cur) > 0 {
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.BFSCtx.errors", 1)
			return err
		}
		for _, node := range st.cur {
			if !visit(node, depth) {
				return nil
			}
			start := verts[uint64(node)]
			end := verts[uint64(node)+1]
			for k := start; k < end; k++ {
				nb := edges[k]
				if isVisited(st.visited, nb) {
					continue
				}
				setVisited(st.visited, nb)
				st.next = append(st.next, nb)
			}
		}
		st.cur, st.next = st.next, st.cur[:0]
		depth++
	}
	return nil
}

// DFS performs iterative depth-first traversal of c starting at src.
// The visit callback receives every reached node and its depth from
// src (depth=0 for src); returning false terminates the traversal
// early. The traversal is iterative (it uses an explicit stack) so
// graphs with arbitrarily long paths do not risk a Go goroutine stack
// overflow. Each node is visited at most once. Visitation order is
// deterministic for any given CSR (it follows the order in which
// out-neighbours appear in the underlying edges array).
//
// DFS is allocation-free on the hot path after the first call.
func DFS[W any](c *csr.CSR[W], src graph.NodeID, visit func(node graph.NodeID, depth int) bool) {
	defer metrics.Time("search.DFS").Stop()
	_ = DFSCtx(context.Background(), c, src, visit)
}

// DFSCtx is the context-aware variant of [DFS]. ctx.Err() is checked
// every 4096 frame pops; on cancellation the traversal returns
// the wrapped ctx.Err() without further visit invocations.
func DFSCtx[W any](ctx context.Context, c *csr.CSR[W], src graph.NodeID, visit func(node graph.NodeID, depth int) bool) error {
	defer metrics.Time("search.DFSCtx").Stop()
	if uint64(src)+1 >= uint64(len(c.VerticesSlice())) {
		return nil
	}
	maxID := c.MaxNodeID()
	st := acquireDFS(bitsetWordsFor(maxID))
	defer releaseDFS(st)

	st.stack = append(st.stack, frontierItem{node: src, depth: 0})
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()

	popCount := 0
	for len(st.stack) > 0 {
		if popCount&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("search.DFSCtx.errors", 1)
				return err
			}
		}
		popCount++
		top := st.stack[len(st.stack)-1]
		st.stack = st.stack[:len(st.stack)-1]
		if isVisited(st.visited, top.node) {
			continue
		}
		setVisited(st.visited, top.node)
		if !visit(top.node, int(top.depth)) {
			return nil
		}
		start := verts[uint64(top.node)]
		end := verts[uint64(top.node)+1]
		for k := end; k > start; k-- {
			nb := edges[k-1]
			if isVisited(st.visited, nb) {
				continue
			}
			st.stack = append(st.stack, frontierItem{node: nb, depth: top.depth + 1})
		}
	}
	return nil
}

// BFSSource is [BFSCtx] over an [AdjacencySource]: breadth-first traversal of
// s's out-arcs from src, invoking visit for every reached node in
// non-decreasing depth order (depth 0 for src) until visit returns false. A
// src that s does not hold visits nothing.
//
// The visited set and the two wavefront buffers are sized by the traversal's
// reach and charged to budget before they grow; a refusal ends the traversal
// with an error wrapping memtrack.ErrPoolExhausted. Everything charged is
// released on return. A nil budget returns [ErrNoBudget]. ctx is checked once
// per level and bounds the source's reads; a read error ends the traversal
// with that error.
//
// Concurrency: BFSSource owns s for its duration; distinct calls need distinct
// sources.
func BFSSource[W any](ctx context.Context, s AdjacencySource[W], src graph.NodeID, budget *memtrack.Account,
	visit func(node graph.NodeID, depth int) bool) error {
	defer metrics.Time("search.BFSSource").Stop()
	sb, err := newStateBudget(budget)
	if err != nil {
		return err
	}
	defer sb.release()
	if ok, err := s.Has(ctx, src); err != nil || !ok {
		return err
	}
	unitV, unitN := mapUnit[struct{}](), sliceUnit[graph.NodeID]()
	var peakV, peakCur, peakNext int
	if err := sb.admit(1, &peakV, unitV); err != nil {
		return err
	}
	if err := sb.admit(1, &peakCur, unitN); err != nil {
		return err
	}
	visited := map[graph.NodeID]struct{}{src: {}}
	cur := []graph.NodeID{src}
	var next []graph.NodeID
	for depth := 0; len(cur) > 0; depth++ {
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.BFSSource.errors", 1)
			return err
		}
		for _, node := range cur {
			if !visit(node, depth) {
				return nil
			}
			var gerr error
			for a := range (nodeArcs[W]{s: s, ctx: ctx, node: node}).each {
				if _, seen := visited[a.To]; seen {
					continue
				}
				if gerr = sb.admit(len(visited)+1, &peakV, unitV); gerr != nil {
					break
				}
				if gerr = sb.admit(len(next)+1, &peakNext, unitN); gerr != nil {
					break
				}
				visited[a.To] = struct{}{}
				next = append(next, a.To)
			}
			if gerr == nil {
				gerr = s.Err()
			}
			if gerr != nil {
				metrics.IncCounter("search.BFSSource.errors", 1)
				return gerr
			}
		}
		cur, next = next, cur[:0]
		peakCur, peakNext = peakNext, peakCur
	}
	return nil
}

// DFSSource is [DFSCtx] over an [AdjacencySource]: iterative depth-first
// traversal of s's out-arcs from src, invoking visit for every reached node
// with its depth until visit returns false. Neighbours are explored in the
// order s yields them, as [DFS] explores them in CSR order. A src that s does
// not hold visits nothing.
//
// The visited set, the explicit stack and the per-node neighbour buffer are
// charged to budget before they grow; a refusal ends the traversal with an
// error wrapping memtrack.ErrPoolExhausted. Everything charged is released on
// return. A nil budget returns [ErrNoBudget]. ctx is checked every 4096 pops
// and bounds the source's reads.
//
// Concurrency: DFSSource owns s for its duration.
func DFSSource[W any](ctx context.Context, s AdjacencySource[W], src graph.NodeID, budget *memtrack.Account,
	visit func(node graph.NodeID, depth int) bool) error {
	defer metrics.Time("search.DFSSource").Stop()
	sb, err := newStateBudget(budget)
	if err != nil {
		return err
	}
	defer sb.release()
	if ok, err := s.Has(ctx, src); err != nil || !ok {
		return err
	}
	unitV, unitS, unitB := mapUnit[struct{}](), sliceUnit[frontierItem](), sliceUnit[graph.NodeID]()
	var peakV, peakS, peakB int
	if err := sb.admit(1, &peakS, unitS); err != nil {
		return err
	}
	visited := make(map[graph.NodeID]struct{})
	stack := []frontierItem{{node: src}}
	var buf []graph.NodeID
	for pops := 0; len(stack) > 0; pops++ {
		if pops&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("search.DFSSource.errors", 1)
				return err
			}
		}
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := visited[top.node]; seen {
			continue
		}
		if err := sb.admit(len(visited)+1, &peakV, unitV); err != nil {
			return err
		}
		visited[top.node] = struct{}{}
		if !visit(top.node, int(top.depth)) {
			return nil
		}
		buf = buf[:0]
		var gerr error
		for a := range (nodeArcs[W]{s: s, ctx: ctx, node: top.node}).each {
			if gerr = sb.admit(len(buf)+1, &peakB, unitB); gerr != nil {
				break
			}
			buf = append(buf, a.To)
		}
		if gerr == nil {
			gerr = s.Err()
		}
		if gerr != nil {
			metrics.IncCounter("search.DFSSource.errors", 1)
			return gerr
		}
		// Push in reverse so the first neighbour is popped first, as DFSCtx
		// does over the CSR run.
		for i := len(buf) - 1; i >= 0; i-- {
			if _, seen := visited[buf[i]]; seen {
				continue
			}
			if err := sb.admit(len(stack)+1, &peakS, unitS); err != nil {
				return err
			}
			stack = append(stack, frontierItem{node: buf[i], depth: top.depth + 1})
		}
	}
	return nil
}
