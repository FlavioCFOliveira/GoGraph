package oracle

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
)

// CapInf is the capacity bound 2^62 of package search/flow: a capacity, or the
// sum of the capacities leaving the source, at or above it is refused with
// flow.ErrCapacityOverflow.
const CapInf = 1 << 62

// FlowEdge is one directed edge of a [Network]: a capacity and a cost per unit.
type FlowEdge struct {
	From, To  int
	Cap, Cost int
}

// Network is a flow problem as an edge list. The algorithms of search/flow
// change the network they run on, so rebuild theirs from this list for every
// call. Treat a Network as immutable.
type Network struct {
	N, Src, Sink int
	Edges        []FlowEdge
}

// NetworkSpec shapes [RandomNetwork].
type NetworkSpec struct {
	// N is the number of vertices, at least 2.
	N int
	// Edges is the number of random edges; 0 draws 2 to 4 per vertex.
	Edges int
	// MaxCap bounds the capacities, drawn in [0, MaxCap]; 0 means 20.
	MaxCap int
	// MaxCost bounds the magnitude of the costs; 0 gives every edge cost 0.
	MaxCost int
	// NegativeCosts admits negative costs; no cycle has a negative cost.
	NegativeCosts bool
	// Simple draws no self-loop and no parallel edge.
	Simple bool
}

// RandomNetwork draws a network whose source and sink differ, with self-loops,
// parallel edges, edges into the source and out of the sink unless spec.Simple.
func RandomNetwork(r *rand.Rand, spec NetworkSpec) *Network {
	if spec.N < 2 {
		panic(fmt.Sprintf("oracle: RandomNetwork: N = %d, want at least 2", spec.N))
	}
	m, maxCap := spec.Edges, spec.MaxCap
	if m == 0 {
		m = spec.N * (2 + r.IntN(3))
	}
	if maxCap == 0 {
		maxCap = 20
	}
	p := r.Perm(spec.N)
	n := &Network{N: spec.N, Src: p[0], Sink: p[1]}
	// Costs are base + p(u) − p(v) with base ≥ 0, so cycles cost ≥ 0.
	potential := make([]int, spec.N)
	if spec.NegativeCosts {
		for i := range potential {
			potential[i] = r.IntN(spec.MaxCost/2 + 1)
		}
	}
	seen := map[[2]int]bool{}
	for range m {
		u, v := r.IntN(spec.N), r.IntN(spec.N)
		if spec.Simple && (u == v || seen[[2]int{u, v}]) {
			continue
		}
		seen[[2]int{u, v}] = true
		cost := r.IntN(spec.MaxCost/2+1) + potential[u] - potential[v]
		n.Edges = append(n.Edges, FlowEdge{From: u, To: v, Cap: r.IntN(maxCap + 1), Cost: cost})
	}
	return n
}

// CapacityCase is a network at the overflow boundary of search/flow.
type CapacityCase struct {
	Name string
	Net  *Network
	// Overflow reports that flow.ErrCapacityOverflow is the documented
	// answer; otherwise Value is the maximum flow.
	Overflow bool
	Value    int
}

// CapacityCases returns the networks on both sides of the bound [CapInf] and a
// negative capacity.
func CapacityCases() []CapacityCase {
	two := func(edges ...FlowEdge) *Network { return &Network{N: 2, Src: 0, Sink: 1, Edges: edges} }
	const half = CapInf / 2
	return []CapacityCase{
		{Name: "largest", Net: two(FlowEdge{0, 1, CapInf - 1, 0}), Value: CapInf - 1},
		{Name: "infinite", Net: two(FlowEdge{0, 1, CapInf, 0}), Overflow: true},
		{Name: "negative", Net: two(FlowEdge{0, 1, -1, 0}), Overflow: true},
		{Name: "cut-below", Net: two(FlowEdge{0, 1, half, 0}, FlowEdge{0, 1, half - 1, 0}), Value: CapInf - 1},
		{Name: "cut-at", Net: two(FlowEdge{0, 1, half, 0}, FlowEdge{0, 1, half, 0}), Overflow: true},
		{Name: "cut-wraps", Net: two(FlowEdge{0, 1, CapInf - 1, 0}, FlowEdge{0, 1, CapInf - 1, 0}, FlowEdge{0, 1, CapInf - 1, 0}), Overflow: true},
	}
}

// MapEdges returns the network with every edge replaced by f(edge): capacities
// or costs scaled by k scale the answers by k.
func (n *Network) MapEdges(f func(FlowEdge) FlowEdge) *Network {
	m := *n
	m.Edges = make([]FlowEdge, len(n.Edges))
	for i, e := range n.Edges {
		m.Edges[i] = f(e)
	}
	return &m
}

// Reverse returns the network with every edge reversed and source and sink
// swapped; the maximum flow and its minimum cost do not change.
func (n *Network) Reverse() *Network {
	m := n.MapEdges(func(e FlowEdge) FlowEdge { e.From, e.To = e.To, e.From; return e })
	m.Src, m.Sink = n.Sink, n.Src
	return m
}

// MaxFlow returns the maximum flow value and one maximum flow per edge, by
// shortest augmenting paths over an explicit edge list (Edmonds and Karp, JACM
// 19(2), 1972; CLRS 3e §26.2). Capacities must be non-negative and the sum
// leaving the source below 2^63.
func MaxFlow(n *Network) (value int, flow []int) {
	flow = make([]int, len(n.Edges))
	for {
		via, ok := n.residualTree(flow)
		if !ok {
			return value, flow
		}
		push := math.MaxInt
		n.walkBack(via, func(e int, forward bool) {
			if forward {
				push = min(push, n.Edges[e].Cap-flow[e])
			} else {
				push = min(push, flow[e])
			}
		})
		n.augment(via, flow, push)
		value += push
	}
}

// residualTree returns, for every vertex reached from the source in the residual
// graph of flow by breadth-first search, the edge that reached it — e+1 when it
// was used forwards, −(e+1) backwards, 0 when not reached (or the source) — and
// whether the sink was reached.
func (n *Network) residualTree(flow []int) (via []int, sink bool) {
	via = make([]int, n.N)
	seen := make([]bool, n.N)
	seen[n.Src] = true
	for queue := []int{n.Src}; len(queue) > 0; queue = queue[1:] {
		for e, edge := range n.Edges {
			switch u := queue[0]; {
			case edge.From == u && !seen[edge.To] && flow[e] < edge.Cap:
				seen[edge.To], via[edge.To] = true, e+1
				queue = append(queue, edge.To)
			case edge.To == u && !seen[edge.From] && flow[e] > 0:
				seen[edge.From], via[edge.From] = true, -(e + 1)
				queue = append(queue, edge.From)
			}
		}
	}
	return via, seen[n.Sink]
}

// walkBack calls visit for every edge of the path via records from the sink
// back to the source.
func (n *Network) walkBack(via []int, visit func(e int, forward bool)) {
	for v := n.Sink; v != n.Src; {
		if e := via[v]; e > 0 {
			visit(e-1, true)
			v = n.Edges[e-1].From
		} else {
			visit(-e-1, false)
			v = n.Edges[-e-1].To
		}
	}
}

func (n *Network) augment(via, flow []int, push int) {
	n.walkBack(via, func(e int, forward bool) {
		if forward {
			flow[e] += push
		} else {
			flow[e] -= push
		}
	})
}

// MinCut returns the capacity of a minimum source–sink cut by trying all
// 2^(N−2) vertex sets, N ≤ 16. It equals the maximum flow (Ford and Fulkerson,
// Can. J. Math. 8, 1956; CLRS 3e Thm 26.6) and shares nothing with augmenting
// paths.
func MinCut(n *Network) int {
	if n.N > 16 {
		panic(fmt.Sprintf("oracle: MinCut: %d vertices, at most 16", n.N))
	}
	best := math.MaxInt
	for set := range 1 << n.N {
		if set>>n.Src&1 == 0 || set>>n.Sink&1 == 1 {
			continue
		}
		capacity := 0
		for _, e := range n.Edges {
			if set>>e.From&1 == 1 && set>>e.To&1 == 0 {
				capacity += e.Cap
			}
		}
		best = min(best, capacity)
	}
	return best
}

// costResidual returns the residual graph of flow with the edge costs as
// weights, and for each of its arcs the edge as in residualTree.
func (n *Network) costResidual(flow []int) (g *Graph[int], via []int) {
	g = &Graph[int]{N: n.N}
	for e, edge := range n.Edges {
		if flow[e] < edge.Cap {
			g.Arcs = append(g.Arcs, Arc[int]{From: nid(edge.From), To: nid(edge.To), W: edge.Cost})
			via = append(via, e+1)
		}
		if flow[e] > 0 {
			g.Arcs = append(g.Arcs, Arc[int]{From: nid(edge.To), To: nid(edge.From), W: -edge.Cost})
			via = append(via, -(e + 1))
		}
	}
	return g, via
}

// MinCostFlow returns the value of a maximum flow and the minimum cost of a flow
// of that value, by successive shortest paths found with [BellmanFord] (Ahuja,
// Magnanti and Orlin §9.7). ok is false when a negative-cost cycle is reachable
// from the source: flow.ErrNegativeCycle.
func MinCostFlow(n *Network) (value, cost int, ok bool) {
	flow := make([]int, len(n.Edges))
	for {
		g, arcVia := n.costResidual(flow)
		dist, fine := BellmanFord(g, nid(n.Src))
		if !fine {
			return 0, 0, false
		}
		if !dist.Reached[n.Sink] {
			return value, cost, true
		}
		// The arcs on a shortest path are the tight ones; a breadth-first
		// tree over them avoids zero-cost cycles.
		via := make([]int, n.N)
		seen := make([]bool, n.N)
		seen[n.Src] = true
		for queue := []int{n.Src}; len(queue) > 0; queue = queue[1:] {
			for i, a := range g.Arcs {
				if a.From == nid(queue[0]) && !seen[a.To] && dist.Dist[a.To] == dist.Dist[a.From]+a.W {
					seen[a.To], via[a.To] = true, arcVia[i]
					queue = append(queue, int(a.To)) //nolint:gosec // vertex id below N
				}
			}
		}
		push := math.MaxInt
		n.walkBack(via, func(e int, forward bool) {
			if forward {
				push = min(push, n.Edges[e].Cap-flow[e])
			} else {
				push = min(push, flow[e])
			}
		})
		n.augment(via, flow, push)
		value += push
		cost += push * dist.Dist[n.Sink]
	}
}

// CheckFlow verifies a maximum flow given per edge (the capacity minus the
// residual capacity of its forward arc): 0 ≤ flow ≤ capacity; conservation at
// every vertex but source and sink; value the net outflow of the source; and no
// residual source–sink path, which makes the vertices still reachable a cut of
// capacity value (CLRS 3e Thm 26.6).
func CheckFlow(n *Network, flow []int, value int) error {
	if len(flow) != len(n.Edges) {
		return fmt.Errorf("%d flows for %d edges", len(flow), len(n.Edges))
	}
	net := make([]int, n.N)
	for i, e := range n.Edges {
		if flow[i] < 0 || flow[i] > e.Cap {
			return fmt.Errorf("edge %d (%d→%d) carries %d of capacity %d", i, e.From, e.To, flow[i], e.Cap)
		}
		net[e.From] += flow[i]
		net[e.To] -= flow[i]
	}
	for v, x := range net {
		if v != n.Src && v != n.Sink && x != 0 {
			return fmt.Errorf("vertex %d has net outflow %d", v, x)
		}
	}
	if net[n.Src] != value {
		return fmt.Errorf("the source sends %d, reported %d", net[n.Src], value)
	}
	if _, sink := n.residualTree(flow); sink {
		return fmt.Errorf("the flow of value %d is not maximum: an augmenting path exists", value)
	}
	return nil
}

// CheckMinCostFlow verifies a minimum-cost maximum flow given per edge:
// [CheckFlow], the cost Σ flow·cost, and no negative-cost cycle in the residual
// graph, the negative cycle optimality condition (Ahuja, Magnanti and Orlin Thm
// 9.1).
func CheckMinCostFlow(n *Network, flow []int, value, cost int) error {
	if err := CheckFlow(n, flow, value); err != nil {
		return err
	}
	sum := 0
	for i, e := range n.Edges {
		sum += flow[i] * e.Cost
	}
	if sum != cost {
		return fmt.Errorf("the flow costs %d, reported %d", sum, cost)
	}
	if g, _ := n.costResidual(flow); HasNegativeCycle(g) {
		return fmt.Errorf("the flow of cost %d is not cheapest: the residual graph has a negative cycle", cost)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Global minimum cut.

// WeightMatrix returns the symmetric n×n matrix, row-major, of the total weight
// of the edges between each pair of ids in the edge view, 0 on the diagonal: the
// input of flow.StoerWagner. Weights must be non-negative integers.
func WeightMatrix[W Weight](g *Graph[W]) []int {
	m := make([]int, g.N*g.N)
	n := nid(g.N)
	for _, a := range g.Arcs {
		if a.From != a.To {
			m[a.From*n+a.To] += int(a.W)
			m[a.To*n+a.From] += int(a.W)
		}
	}
	return m
}

// cutWeight returns the weight between the vertices with side true and false.
func cutWeight(w []int, n int, side []bool) int {
	sum := 0
	for i := range n {
		for j := range n {
			if side[i] && !side[j] {
				sum += w[i*n+j]
			}
		}
	}
	return sum
}

// GlobalMinCut returns the weight of a minimum cut of the undirected graph with
// weight matrix w over n vertices by trying all 2^(n−1)−1 bipartitions, n ≤ 16;
// 0 for n ≤ 1.
func GlobalMinCut(w []int, n int) int {
	if n > 16 {
		panic(fmt.Sprintf("oracle: GlobalMinCut: %d vertices, at most 16", n))
	}
	best := math.MaxInt
	side := make([]bool, n)
	for set := 1; set < 1<<max(0, n-1); set++ { // vertex n−1 stays outside
		for i := range side {
			side[i] = set>>i&1 == 1
		}
		best = min(best, cutWeight(w, n, side))
	}
	if best == math.MaxInt {
		return 0
	}
	return best
}

// GlobalMinCutByFlow returns the same value as the smallest of the n−1 minimum
// cuts between vertex 0 and each other vertex ([MaxFlow]): a second reference,
// for larger n.
func GlobalMinCutByFlow(w []int, n int) int {
	net := &Network{N: n}
	for i := range n {
		for j := range n {
			if i != j && w[i*n+j] > 0 {
				net.Edges = append(net.Edges, FlowEdge{From: i, To: j, Cap: w[i*n+j]})
			}
		}
	}
	best := math.MaxInt
	for net.Sink = 1; net.Sink < n; net.Sink++ {
		value, _ := MaxFlow(net)
		best = min(best, value)
	}
	if best == math.MaxInt {
		return 0
	}
	return best
}

// CheckGlobalCut verifies the witness of a global cut: a and b partition [0, n),
// both non-empty when n ≥ 2, and weight is the weight between them. That weight
// is minimum only if it equals [GlobalMinCut].
func CheckGlobalCut(w []int, n int, a, b []int, weight int) error {
	if n >= 2 && (len(a) == 0 || len(b) == 0) {
		return fmt.Errorf("an empty side: %v | %v", a, b)
	}
	all := append(slices.Clone(a), b...)
	slices.Sort(all)
	if len(all) != n || (n > 0 && (all[0] != 0 || all[n-1] != n-1)) || len(slices.Compact(slices.Clone(all))) != n {
		return fmt.Errorf("%v and %v do not partition [0, %d)", a, b, n)
	}
	side := make([]bool, n)
	for _, v := range a {
		side[v] = true
	}
	if got := cutWeight(w, n, side); got != weight {
		return fmt.Errorf("the cut %v | %v weighs %d, reported %d", a, b, got, weight)
	}
	return nil
}
