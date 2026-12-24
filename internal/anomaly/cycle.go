package anomaly

// cycle.go — finding the cycles a phenomenon is defined over.
//
// # Why not "any cycle"
//
// Classifying a history needs more than "the graph has a cycle": the phenomena
// are distinguished by WHICH edges a cycle is made of, and the same graph can
// hold a permitted write-skew cycle and a forbidden lost-update cycle at once.
// So the search enumerates distinct simple cycles and hands each to
// [classifyCycle], rather than answering a yes/no reachability question.
//
// # Why it is bounded, and why the bound is loud
//
// The number of simple cycles in a graph is exponential in the worst case. A
// checker that hangs on a large history is a checker nobody attaches, so the
// enumeration is bounded — and hitting the bound sets [Report.Truncated]. A bound
// that quietly turned a large history into a clean verdict would be the exact
// failure mode this whole package exists to remove: evidence that says nothing
// while looking like it says everything. So no verdict rests on the enumeration:
// [witnessCycles] decides every forbidden phenomenon without a bound, and only
// where it cannot is the verdict INCONCLUSIVE ([Report.Undecided]).
//
// The common case is cheap. A correct system's DSG is acyclic, Tarjan settles
// that in linear time, and the enumeration never runs at all.
//
// # Why the search is pruned by distance-to-start
//
// The cycle bound counts cycles EMITTED, not paths EXPLORED. Without pruning,
// the walk from a start node explores every simple path of up to
// [maxCycleLength] edges inside the component, and in a dense component almost
// none of them can close back to the start within the length limit. Measured on
// a 179-transaction, 1004-edge history from TestDefectiveBuildIsDetectedAndNamed,
// that unpruned walk took 8.4 s (57.8 s under -race) — the cost of a CI package
// that once ran for 1262 s.
//
// So, per start node, a reverse breadth-first search limited to
// maxCycleLength-1 hops computes each member's distance back to the start, and
// the walk never enters a node from which the start is unreachable in the
// length that remains. The pruning is EXACT: a skipped subtree cannot contain a
// cycle of at most maxCycleLength edges through the start, so the cycles found,
// their order, and the truncation point are identical to the unpruned search.

import "sort"

// findCycles returns the distinct simple cycles of the DSG, and whether the
// search was truncated.
//
// Distinct means distinct as a SET of edges: the same cycle discovered from a
// different starting node is one cycle, not several.
func findCycles(g *DSG) ([][]Edge, bool) {
	var (
		out       [][]Edge
		seen      = make(map[string]struct{}, 16)
		truncated bool
	)
	for _, comp := range sccs(g) {
		if len(comp) == 1 && !hasSelfPath(g, comp[0]) {
			continue
		}
		in := make(map[TxID]struct{}, len(comp))
		for _, id := range comp {
			in[id] = struct{}{}
		}
		rev := reverseEdges(g, in)
		for _, start := range comp {
			if len(out) >= maxCyclesExamined {
				truncated = true
				return out, truncated
			}
			dist := distancesTo(rev, start)
			enumerateFrom(g, in, dist, start, &out, seen, &truncated)
			if truncated {
				return out, truncated
			}
		}
	}
	return out, truncated
}

// enumerateFrom walks simple cycles that begin and end at start, restricted to
// the strongly connected component `in`.
//
// Only nodes greater than or equal to start are visited, which is the standard
// device for emitting each cycle from exactly one starting node rather than once
// per member. dist holds, for every node that can reach start within
// maxCycleLength-1 edges through such nodes, that shortest distance; a node
// absent from it, or too far for the length that remains, is never entered.
func enumerateFrom(g *DSG, in map[TxID]struct{}, dist map[TxID]int, start TxID, out *[][]Edge, seen map[string]struct{}, truncated *bool) {
	path := make([]Edge, 0, maxCycleLength)
	onPath := map[TxID]bool{start: true}

	var walk func(cur TxID)
	walk = func(cur TxID) {
		if *truncated || len(*out) >= maxCyclesExamined {
			*truncated = len(*out) >= maxCyclesExamined
			return
		}
		if len(path) >= maxCycleLength {
			return
		}
		for _, e := range g.Out[cur] {
			if _, ok := in[e.To]; !ok || e.To < start {
				continue
			}
			if e.To == start {
				path = append(path, e)
				if key := cycleKey(path); key != "" {
					if _, dup := seen[key]; !dup {
						seen[key] = struct{}{}
						c := make([]Edge, len(path))
						copy(c, path)
						*out = append(*out, c)
					}
				}
				path = path[:len(path)-1]
				if len(*out) >= maxCyclesExamined {
					*truncated = true
					return
				}
				continue
			}
			if onPath[e.To] {
				continue
			}
			// Taking e makes the path len(path)+1 edges long; closing the cycle
			// from e.To needs at least d more. Prune when that cannot fit.
			if d, ok := dist[e.To]; !ok || len(path)+1+d > maxCycleLength {
				continue
			}
			onPath[e.To] = true
			path = append(path, e)
			walk(e.To)
			path = path[:len(path)-1]
			onPath[e.To] = false
			if *truncated {
				return
			}
		}
	}
	walk(start)
}

// reverseEdges returns, for every member of the component `in`, the members
// with an edge into it. A parallel edge repeats the predecessor, which the
// distance search tolerates: it skips nodes it has already reached.
func reverseEdges(g *DSG, in map[TxID]struct{}) map[TxID][]TxID {
	rev := make(map[TxID][]TxID, len(in))
	for from := range in {
		for _, e := range g.Out[from] {
			if _, ok := in[e.To]; ok {
				rev[e.To] = append(rev[e.To], from)
			}
		}
	}
	return rev
}

// distancesTo returns the shortest distance from each node to start, following
// edges forward, restricted to nodes not below start and to at most
// maxCycleLength-1 edges. start itself is at distance 0.
//
// The depth limit keeps the cost local: the search touches only the
// neighbourhood the cycle walk could reach anyway, so a component of tens of
// thousands of transactions does not cost a full traversal per start node.
func distancesTo(rev map[TxID][]TxID, start TxID) map[TxID]int {
	dist := map[TxID]int{start: 0}
	frontier := []TxID{start}
	for depth := 1; depth < maxCycleLength && len(frontier) > 0; depth++ {
		var next []TxID
		for _, v := range frontier {
			for _, u := range rev[v] {
				if u < start {
					continue
				}
				if _, done := dist[u]; done {
					continue
				}
				dist[u] = depth
				next = append(next, u)
			}
		}
		frontier = next
	}
	return dist
}

// cycleKey canonicalises a cycle so the same edge set is emitted once. The
// rotation is normalised to start at the lowest transaction id, and the edges
// carry their dependency kind and key, so two cycles over the same transactions
// but different dependency kinds stay distinct — which matters, because the
// dependency kinds are exactly what the classification turns on.
func cycleKey(path []Edge) string {
	if len(path) == 0 {
		return ""
	}
	lo := 0
	for i := 1; i < len(path); i++ {
		if path[i].From < path[lo].From {
			lo = i
		}
	}
	b := make([]byte, 0, len(path)*24)
	for i := range path {
		e := path[(lo+i)%len(path)]
		b = appendUint(b, uint64(e.From))
		b = append(b, '-')
		b = append(b, e.Dep.String()...)
		b = append(b, '(')
		b = append(b, e.Key...)
		b = append(b, ')', '>')
		b = appendUint(b, uint64(e.To))
		b = append(b, ';')
	}
	return string(b)
}

func appendUint(b []byte, v uint64) []byte {
	if v == 0 {
		return append(b, '0')
	}
	var tmp [20]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(b, tmp[i:]...)
}

// hasSelfPath reports whether a single-node component nonetheless carries a
// cycle, i.e. an edge from the node to itself. [BuildDSG] refuses to add one, so
// this is always false today; it is here because a future edge kind that DID
// allow self-dependence would otherwise be silently unreachable.
func hasSelfPath(g *DSG, id TxID) bool {
	for _, e := range g.Out[id] {
		if e.To == id {
			return true
		}
	}
	return false
}

// sccs returns the strongly connected components of the DSG, using Tarjan's
// algorithm, iteratively.
//
// Iteratively rather than recursively because a history from a long soak run has
// tens of thousands of transactions in one chain, and a recursive Tarjan would
// exhaust the goroutine stack on exactly the histories the checker exists for.
//
// Components come back with their members sorted, and in a deterministic order,
// so the whole classification is reproducible.
func sccs(g *DSG) [][]TxID {
	index := make(map[TxID]int, len(g.Nodes))
	low := make(map[TxID]int, len(g.Nodes))
	onStack := make(map[TxID]bool, len(g.Nodes))
	var stack []TxID
	var out [][]TxID
	next := 0

	type frame struct {
		node TxID
		edge int
	}

	for _, root := range g.Nodes {
		if _, done := index[root]; done {
			continue
		}
		work := []frame{{node: root}}
		index[root], low[root] = next, next
		next++
		stack = append(stack, root)
		onStack[root] = true

		for len(work) > 0 {
			f := &work[len(work)-1]
			edges := g.Out[f.node]
			if f.edge < len(edges) {
				w := edges[f.edge].To
				f.edge++
				if _, seen := index[w]; !seen {
					index[w], low[w] = next, next
					next++
					stack = append(stack, w)
					onStack[w] = true
					work = append(work, frame{node: w})
				} else if onStack[w] {
					if index[w] < low[f.node] {
						low[f.node] = index[w]
					}
				}
				continue
			}
			// Finished this node: pop it, propagate its lowlink, and close a
			// component when it is a root.
			v := f.node
			work = work[:len(work)-1]
			if len(work) > 0 {
				p := work[len(work)-1].node
				if low[v] < low[p] {
					low[p] = low[v]
				}
			}
			if low[v] == index[v] {
				var comp []TxID
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					comp = append(comp, w)
					if w == v {
						break
					}
				}
				sort.Slice(comp, func(i, j int) bool { return comp[i] < comp[j] })
				out = append(out, comp)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// witnessCycles finds, for every strongly connected component of the DSG, one
// shortest cycle of each forbidden phenomenon that the bounded
// enumeration did not report, and returns those cycles.
//
// # Why it exists
//
// [findCycles] only enumerates cycles of at most [maxCycleLength] edges. A
// component can hold no cycle that short and still be cyclic: a reader that is
// many versions stale closes its G-single cycle only through the whole write
// chain between the version it read and the one it missed. rmp #3229 saved such
// a history, a fractured read whose shortest G-single cycle has 43 edges, and the
// checker called it CLEAN. The bounds on length and number exist to keep the
// ENUMERATION finite; they must never decide the VERDICT, so every forbidden class is also
// decided here exhaustively, in polynomial time:
//
//   - G0 and G1c: a cycle of only ww edges, or of only ww and wr edges, exists
//     exactly when that subgraph has a non-trivial strongly connected component.
//   - G-single: an rw edge u->v lies on a cycle with no other rw edge exactly
//     when v reaches u over ww and wr edges. The breadth-first path is simple.
//   - G-nonadjacent: a breadth-first search over (transaction, last edge was rw)
//     states finds the shortest closed walk whose rw edges are pairwise
//     non-adjacent. A SIMPLE such walk is a witness. A walk that repeats a
//     transaction is not a cycle the checker may report, and when only such
//     walks exist the second result is true: the caller must treat the verdict
//     as inconclusive, never as clean.
//
// A component that still has no reported cycle gets its shortest cycle, which
// is then necessarily G2-item (write skew) and reported as permitted, so a
// cyclic graph never yields an empty report.
//
// Each witness is a real simple cycle of the graph and is named by
// [classifyCycle] like any other, so this search can add a violation only where
// one exists. Cycles already in found are not repeated.
func witnessCycles(g *DSG, found [][]Edge) ([][]Edge, bool) {
	comps := sccs(g)
	compOf := make(map[TxID]int, len(g.Nodes))
	for i, comp := range comps {
		for _, id := range comp {
			compOf[id] = i
		}
	}
	seen := make(map[string]struct{}, len(found))
	have := make(map[int]map[Phenomenon]bool, len(comps))
	mark := func(c []Edge) {
		ci := compOf[c[0].From]
		if have[ci] == nil {
			have[ci] = make(map[Phenomenon]bool, 4)
		}
		have[ci][cycleType(c)] = true
	}
	for _, c := range found {
		seen[cycleKey(c)] = struct{}{}
		mark(c)
	}

	var (
		out       [][]Edge
		undecided bool
	)
	emit := func(c []Edge) {
		if c == nil {
			return
		}
		key := cycleKey(c)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		mark(c)
		out = append(out, c)
	}
	notRW := func(d Dep) bool { return d != RW }
	onlyWW := func(d Dep) bool { return d == WW }

	for ci, comp := range comps {
		if len(comp) == 1 {
			continue // BuildDSG adds no self-edge, so a singleton is acyclic
		}
		in := make(map[TxID]struct{}, len(comp))
		for _, id := range comp {
			in[id] = struct{}{}
		}
		hv := func(p Phenomenon) bool { return have[ci][p] }
		if !hv(G0) {
			emit(subgraphCycle(g, comp, in, onlyWW, onlyWW))
		}
		if !hv(G1c) {
			emit(subgraphCycle(g, comp, in, notRW, func(d Dep) bool { return d == WR }))
		}
		if !hv(GSingle) {
			emit(singleRWCycle(g, comp, in))
		}
		if !hv(G0) && !hv(G1c) && !hv(GSingle) && !hv(GNonadjacent) {
			// Only a component with no forbidden cycle yet can still come back
			// clean, so only there does an undecided search change the verdict.
			c, walkOnly := nonAdjacentCycle(g, comp, in)
			emit(c)
			undecided = undecided || walkOnly
		}
		if len(have[ci]) == 0 {
			emit(subgraphCycle(g, comp, in, func(Dep) bool { return true }, func(Dep) bool { return true }))
		}
	}
	return out, undecided
}

// subgraphCycle returns a shortest cycle through some edge whose kind satisfies
// through, using only edges whose kind satisfies allow (through must imply
// allow), or nil when the allowed subgraph of the component has no such cycle.
//
// An edge lies on a cycle of a graph exactly when both its ends are in the same
// strongly connected component of it, so one Tarjan pass over the allowed
// subgraph decides existence, and one breadth-first search closes the first
// qualifying edge in deterministic order.
func subgraphCycle(g *DSG, comp []TxID, in map[TxID]struct{}, allow, through func(Dep) bool) []Edge {
	sub := &DSG{Out: make(map[TxID][]Edge, len(comp)), Nodes: comp}
	for _, id := range comp {
		for _, e := range g.Out[id] {
			if _, ok := in[e.To]; ok && allow(e.Dep) {
				sub.Out[id] = append(sub.Out[id], e)
			}
		}
	}
	subComp := make(map[TxID]int, len(comp))
	for i, c := range sccs(sub) {
		for _, id := range c {
			subComp[id] = i
		}
	}
	for _, id := range comp {
		for _, e := range sub.Out[id] {
			if !through(e.Dep) || subComp[e.From] != subComp[e.To] {
				continue
			}
			parent := bfsTree(sub, in, e.To, allow)
			return closeCycle(e, parent)
		}
	}
	return nil
}

// singleRWCycle returns a shortest cycle with exactly one anti-dependency edge
// in the component, or nil when there is none.
//
// An rw edge u->v closes such a cycle exactly when v reaches u without another
// rw edge. One search per distinct target v answers that for every rw edge into
// it, so the cost is O(V·E) in the worst case and nothing when the component has
// no rw edge.
func singleRWCycle(g *DSG, comp []TxID, in map[TxID]struct{}) []Edge {
	notRW := func(d Dep) bool { return d != RW }
	trees := make(map[TxID]map[TxID]Edge, 8)
	for _, u := range comp {
		for _, e := range g.Out[u] {
			if _, ok := in[e.To]; !ok || e.Dep != RW {
				continue
			}
			parent, ok := trees[e.To]
			if !ok {
				parent = bfsTree(g, in, e.To, notRW)
				trees[e.To] = parent
			}
			if c := closeCycle(e, parent); c != nil {
				return c
			}
		}
	}
	return nil
}

// rwState is a transaction reached by a walk, and whether the walk's last edge
// was an anti-dependency.
type rwState struct {
	id     TxID
	lastRW bool
}

// nonAdjacentCycle returns a simple cycle of the component carrying at least one
// anti-dependency edge, none followed by another, and reports whether the search
// found only NON-simple closed walks of that shape.
//
// Each search starts just after an rw edge u->v, at (v, lastRW=true), may never
// take an rw edge directly after one, and succeeds on reaching (u, lastRW=false):
// the edge into u must not be rw, because the cycle continues with u->v. The
// search is over states rather than transactions, so its shortest walk may
// visit a transaction twice; such a walk is not a cycle and is not reported.
func nonAdjacentCycle(g *DSG, comp []TxID, in map[TxID]struct{}) ([]Edge, bool) {
	type step struct {
		prev rwState
		e    Edge
	}
	walkOnly := false
	searched := make(map[TxID]map[rwState]step, 8)
	for _, u := range comp {
		for _, first := range g.Out[u] {
			if _, ok := in[first.To]; !ok || first.Dep != RW {
				continue
			}
			v := first.To
			parent, ok := searched[v]
			if !ok {
				src := rwState{id: v, lastRW: true}
				parent = map[rwState]step{src: {}}
				queue := []rwState{src}
				for len(queue) > 0 {
					cur := queue[0]
					queue = queue[1:]
					for _, e := range g.Out[cur.id] {
						if _, ok := in[e.To]; !ok || (cur.lastRW && e.Dep == RW) {
							continue
						}
						nxt := rwState{id: e.To, lastRW: e.Dep == RW}
						if _, done := parent[nxt]; done {
							continue
						}
						parent[nxt] = step{prev: cur, e: e}
						queue = append(queue, nxt)
					}
				}
				searched[v] = parent
			}
			target := rwState{id: u, lastRW: false}
			if _, ok := parent[target]; !ok || u == v {
				continue
			}
			var rev []Edge
			for s := target; s != (rwState{id: v, lastRW: true}); s = parent[s].prev {
				rev = append(rev, parent[s].e)
			}
			c := make([]Edge, 0, len(rev)+1)
			c = append(c, first)
			for i := len(rev) - 1; i >= 0; i-- {
				c = append(c, rev[i])
			}
			if !simpleCycle(c) {
				walkOnly = true
				continue
			}
			return c, false
		}
	}
	return nil, walkOnly
}

// simpleCycle reports whether no transaction is left twice by the cycle's edges.
func simpleCycle(c []Edge) bool {
	from := make(map[TxID]struct{}, len(c))
	for _, e := range c {
		if _, dup := from[e.From]; dup {
			return false
		}
		from[e.From] = struct{}{}
	}
	return true
}

// bfsTree runs a breadth-first search from src over the edges of the component
// whose kind satisfies allow, and returns, for every transaction reached other
// than src, the edge that first reached it.
func bfsTree(g *DSG, in map[TxID]struct{}, src TxID, allow func(Dep) bool) map[TxID]Edge {
	parent := make(map[TxID]Edge, 16)
	queue := []TxID{src}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range g.Out[cur] {
			if _, ok := in[e.To]; !ok || !allow(e.Dep) || e.To == src {
				continue
			}
			if _, done := parent[e.To]; done {
				continue
			}
			parent[e.To] = e
			queue = append(queue, e.To)
		}
	}
	return parent
}

// closeCycle returns the cycle formed by edge first (u->v) and the search-tree
// path from v back to u, or nil when the tree does not reach u.
func closeCycle(first Edge, parent map[TxID]Edge) []Edge {
	if _, ok := parent[first.From]; !ok {
		return nil
	}
	var rev []Edge
	for id := first.From; id != first.To; {
		e := parent[id]
		rev = append(rev, e)
		id = e.From
	}
	c := make([]Edge, 0, len(rev)+1)
	c = append(c, first)
	for i := len(rev) - 1; i >= 0; i-- {
		c = append(c, rev[i])
	}
	return c
}
