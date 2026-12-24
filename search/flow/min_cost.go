package flow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrNegativeCycle is returned by [MinCostMaxFlowCtx] when the
// Bellman-Ford bootstrap on a network containing negative-cost arcs
// detects a negative-cost cycle reachable from the source. SSP cannot
// converge in that case and the caller must restructure the network.
var ErrNegativeCycle = errors.New("flow: MinCostMaxFlow detected a negative cycle in the residual graph")

// CostNetwork extends [Network] with a per-edge cost. AddEdge takes
// a (capacity, cost) pair; reverse edges receive cost = -cost so the
// residual cost of cancelling forward flow is correctly reflected.
//
// Concurrency contract identical to [Network]: not safe for
// concurrent mutation; one CostNetwork per goroutine.
type CostNetwork struct {
	*Network
	cost []int
}

// NewCostNetwork returns an empty cost-network with n nodes.
func NewCostNetwork(n int) *CostNetwork {
	return &CostNetwork{Network: NewNetwork(n)}
}

// AddCostEdge inserts a directed edge from src to dst with the given
// capacity and per-unit cost. The reverse edge is created with zero
// capacity and -cost.
//
// src and dst must lie in [0, N()). Otherwise AddCostEdge stores
// nothing and marks the network invalid for good: [MinCostMaxFlowCtx]
// then returns (0, 0, error wrapping [ErrInvalidEndpoints]) and
// [MinCostMaxFlow] returns (0, 0).
func (g *CostNetwork) AddCostEdge(src, dst, capacity, cost int) {
	if !g.acceptEdge(src, dst) {
		return
	}
	g.heads[src] = append(g.heads[src], len(g.edgeTo))
	g.edgeTo = append(g.edgeTo, dst)
	g.cap = append(g.cap, capacity)
	g.cost = append(g.cost, cost)
	g.heads[dst] = append(g.heads[dst], len(g.edgeTo))
	g.edgeTo = append(g.edgeTo, src)
	g.cap = append(g.cap, 0)
	g.cost = append(g.cost, -cost)
}

// MinCostMaxFlow runs Successive Shortest Paths on g, pushing flow
// along the cheapest augmenting path discovered by Dijkstra over
// reduced edge costs. Returns (totalFlow, totalCost).
//
// Negative arc costs are supported: when any arc has cost<0 the
// algorithm runs a Bellman-Ford bootstrap on the residual graph to
// initialise the node potentials so that reduced costs are
// non-negative from the first Dijkstra round onward. A negative-cost
// cycle reachable from src is reported by [MinCostMaxFlowCtx] via
// [ErrNegativeCycle]; this non-context entry point silently returns
// (0, 0) in that case.
//
// SSP runs at most O(V * E) Dijkstras for unit-capacity networks
// and O(F * E log V) for general networks where F is the resulting
// flow magnitude — adequate for assignment-style problems with
// modest source/sink counts.
//
// If the network's capacities could overflow the int64 flow
// accumulation, or the minimum cost does not fit int64 (see
// [ErrCapacityOverflow]), MinCostMaxFlow returns (0, 0) rather than
// wrapped values; use [MinCostMaxFlowCtx] to receive the typed error.
func MinCostMaxFlow(g *CostNetwork, src, sink int) (flow, cost int) {
	defer metrics.Time("search.flow.MinCostMaxFlow").Stop()
	out, c, _ := MinCostMaxFlowCtx(context.Background(), g, src, sink)
	return out, c
}

// MinCostMaxFlowCtx is the context-aware variant of [MinCostMaxFlow].
// ctx.Err() is checked at every SSP iteration and every pass of a
// Bellman-Ford run; on cancellation returns (partialFlow, partialCost,
// wrapped ctx.Err()), a partial cost below the int range being reported
// as the smallest int.
//
// Negative arc costs are supported via a Bellman-Ford bootstrap; if a
// negative cycle is reachable from src, returns
// (0, 0, [ErrNegativeCycle]) without performing any augmentation.
//
// Before any work it validates that the capacities cannot overflow the
// int64 flow accumulation, returning (0, 0, [ErrCapacityOverflow])
// otherwise. Costs may be any int: the answer is exact when the minimum
// cost fits int64, and (0, 0, [ErrCapacityOverflow]) when it does not.
// When the cost of an arc, a path or the flow reaches about 2^60, the
// run continues in arbitrary-precision arithmetic with one O(V * E)
// shortest-path search per augmentation, which is much slower.
func MinCostMaxFlowCtx(ctx context.Context, g *CostNetwork, src, sink int) (totalFlow, totalCost int, err error) {
	defer metrics.Time("search.flow.MinCostMaxFlowCtx").Stop()
	err = validateEndpoints(g.Network, src, sink)
	if err == nil {
		err = validateCapacities(g.Network, src)
	}
	if err == nil {
		totalFlow, totalCost, err = minCostFlow(ctx, g, src, sink)
	}
	if err != nil {
		metrics.IncCounter("search.flow.MinCostMaxFlowCtx.errors", 1)
	}
	return totalFlow, totalCost, err
}

// costLimit bounds the magnitudes the int arithmetic of [minCostFlow]
// works on: with every arc cost, node potential and settled distance
// below it, a tentative distance is the sum of four such values and stays
// below the unreachable marker [capInf]. Larger values are handled by
// [minCostFlowBig].
const costLimit = 1 << 60

// withinCostLimit reports |c| < costLimit.
func withinCostLimit(c int) bool { return -costLimit < c && c < costLimit }

// minCostFlow is canonical SSP with potentials: Bellman-Ford bootstrap,
// then one Dijkstra on reduced costs per augmentation. At the first
// magnitude it cannot handle it hands the residual network and the totals
// over to [minCostFlowBig]; every augmentation keeps the network free of
// negative cycles, so the run can continue from there.
func minCostFlow(ctx context.Context, g *CostNetwork, src, sink int) (totalFlow, totalCost int, err error) {
	n := g.N()
	negative, small := scanCosts(g)
	if !small {
		return minCostFlowBig(ctx, g, src, sink, 0, 0)
	}
	potential := make([]int, n)
	// Bootstrap potentials if any arc has negative cost. With purely
	// non-negative costs the zero-initialised potential vector
	// already satisfies the SSP invariant rc>=0.
	if negative {
		pot, berr := bellmanFordBootstrap(ctx, g, src)
		if errors.Is(berr, errCostRange) {
			return minCostFlowBig(ctx, g, src, sink, 0, 0)
		}
		if berr != nil {
			return 0, 0, berr
		}
		potential = pot
	}
	dist := make([]int, n)
	parentEdge := make([]int, n)
	// pq is the Dijkstra frontier, allocated once and reused (reset to [:0])
	// on every SSP iteration so the successive-shortest-paths loop does not
	// reallocate a heap each round.
	pq := make(mcmfHeap, 0, n)
	for {
		if cerr := ctx.Err(); cerr != nil {
			return totalFlow, totalCost, cerr
		}
		// Dijkstra on reduced costs.
		const inf = capInf
		for i := range dist {
			dist[i] = inf
			parentEdge[i] = -1
		}
		dist[src] = 0
		pq = pq[:0]
		pq.push(mcmfItem{node: src, dist: 0})
		for pq.len() > 0 {
			it := pq.pop()
			if it.dist > dist[it.node] {
				continue
			}
			if it.dist >= costLimit {
				return minCostFlowBig(ctx, g, src, sink, totalFlow, totalCost)
			}
			for _, e := range g.heads[it.node] {
				if g.cap[e] <= 0 {
					continue
				}
				to := g.edgeTo[e]
				rc := g.cost[e] + potential[it.node] - potential[to]
				// SSP invariant: after a correct potential update the
				// reduced cost on every residual arc with cap>0 is
				// non-negative. A negative rc here is a programmer
				// error — bootstrap should have caught the negative-
				// cycle case, and the potential update at the bottom
				// of every iteration preserves the invariant.
				if rc < 0 {
					return totalFlow, totalCost, fmt.Errorf(
						"flow: MinCostMaxFlow internal invariant violated: rc=%d (cost=%d, potU=%d, potV=%d, u=%d, v=%d)",
						rc, g.cost[e], potential[it.node], potential[to], it.node, to,
					)
				}
				cand := it.dist + rc
				if cand < dist[to] {
					dist[to] = cand
					parentEdge[to] = e
					pq.push(mcmfItem{node: to, dist: cand})
				}
			}
		}
		if dist[sink] == inf {
			return totalFlow, totalCost, nil
		}
		// Update potentials: only for nodes the Dijkstra reached.
		// Leaving unreachable nodes' potentials untouched preserves
		// the property that their (unused) arcs are never
		// rc-evaluated, since those nodes are never popped.
		within := true
		for i := range potential {
			if dist[i] < inf {
				potential[i] += dist[i]
				within = within && withinCostLimit(potential[i])
			}
		}
		push := g.bottleneck(parentEdge, src, sink)
		// The potential of src stays 0, so that of sink is the cost of the
		// path.
		cost, ok := addProduct(totalCost, push, potential[sink])
		if !ok {
			return minCostFlowBig(ctx, g, src, sink, totalFlow, totalCost)
		}
		g.augment(parentEdge, src, sink, push)
		totalFlow += push
		totalCost = cost
		if !within {
			return minCostFlowBig(ctx, g, src, sink, totalFlow, totalCost)
		}
	}
}

// bottleneck returns the smallest residual capacity on the path that
// parentEdge records from src to sink.
func (g *Network) bottleneck(parentEdge []int, src, sink int) int {
	push := capInf
	for v := sink; v != src; {
		e := parentEdge[v]
		push = min(push, g.cap[e])
		v = g.edgeTo[e^1]
	}
	return push
}

// augment pushes push units along the path that parentEdge records.
func (g *Network) augment(parentEdge []int, src, sink, push int) {
	for v := sink; v != src; {
		e := parentEdge[v]
		g.cap[e] -= push
		g.cap[e^1] += push
		v = g.edgeTo[e^1]
	}
}

// addProduct returns total + units*cost for units >= 0, and false when the
// product or the sum leaves the int range.
func addProduct(total, units, cost int) (int, bool) {
	magnitude := uint64(cost)
	if cost < 0 {
		magnitude = -magnitude // exact for math.MinInt too
	}
	hi, lo := bits.Mul64(uint64(units), magnitude)
	if hi != 0 || lo > math.MaxInt {
		return 0, false
	}
	if cost < 0 {
		return total - int(lo), total >= math.MinInt+int(lo)
	}
	return total + int(lo), total <= math.MaxInt-int(lo)
}

// scanCosts reports whether a residual arc (cap>0) carries a negative cost,
// and whether the costs of all of them are within [costLimit]. Reverse arcs
// start with cap=0; the magnitude of their cost is that of the forward arc.
func scanCosts(g *CostNetwork) (negative, small bool) {
	small = true
	for e, c := range g.cost {
		if g.cap[e] > 0 {
			negative = negative || c < 0
			small = small && withinCostLimit(c)
		}
	}
	return negative, small
}

// errCostRange reports that [bellmanFordBootstrap] met a distance beyond
// [costLimit]; it never leaves the package.
var errCostRange = errors.New("flow: path cost beyond the int arithmetic")

// bellmanFordBootstrap computes shortest-path distances on the
// residual graph of g, restricted to arcs with cap>0, starting from
// src. Returns the potential vector to install in
// [minCostFlow]; unreachable nodes carry the zero potential.
// Returns [ErrNegativeCycle] if a negative-cost cycle reachable from
// src is detected, and errCostRange when a distance leaves the range
// [costLimit] allows. The arc costs must be within that range.
//
// canonical Bellman-Ford: V-1 relaxation passes + one cycle-detection pass + cleanup
func bellmanFordBootstrap(ctx context.Context, g *CostNetwork, src int) ([]int, error) {
	n := g.N()
	const inf = capInf
	dist := make([]int, n)
	for i := range dist {
		dist[i] = inf
	}
	dist[src] = 0
	// relax applies every residual arc once and reports a change. The
	// distance of u is read once, so a self-loop cannot drive it out of
	// range within a pass.
	relax := func() (changed bool, err error) {
		for u := 0; u < n; u++ {
			du := dist[u]
			if du == inf {
				continue
			}
			if !withinCostLimit(du) {
				return false, errCostRange
			}
			for _, e := range g.heads[u] {
				if g.cap[e] <= 0 {
					continue
				}
				v := g.edgeTo[e]
				if cand := du + g.cost[e]; cand < dist[v] {
					dist[v] = cand
					changed = true
				}
			}
		}
		return changed, nil
	}
	// Poll cancellation at each pass boundary so a deadline on
	// MinCostMaxFlowCtx bounds the O(V*E) potential bootstrap as well as the
	// SSP loop that follows (which already polls per iteration).
	for pass := 0; pass < n; pass++ {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		changed, err := relax()
		if err != nil {
			return nil, err
		}
		if !changed {
			break
		}
		// V-1 passes settle every shortest path; a change in one more
		// reveals a negative cycle reachable from src.
		if pass == n-1 {
			return nil, ErrNegativeCycle
		}
	}
	// Replace inf with 0 for unreachable nodes: those nodes are never
	// popped by Dijkstra (they keep dist=inf there too), so their
	// potential value is irrelevant for rc evaluation. Zero keeps the
	// arithmetic safe and avoids a sentinel-aware Dijkstra path.
	for i := range dist {
		if dist[i] == inf {
			dist[i] = 0
		}
	}
	return dist, nil
}

type mcmfItem struct {
	dist int
	node int
}

// mcmfHeap is a monomorphic binary min-heap of mcmfItem keyed on dist. It
// replaces a container/heap-driven mcmfPQ so the inner Dijkstra loop carries no
// interface dispatch and no any-boxing of items, and its backing slice is
// reused across SSP iterations (reset with [:0]) rather than reallocated each
// round. Pop order is identical to the heap.Interface version (ascending
// dist), so the min-cost max-flow result is unchanged.
type mcmfHeap []mcmfItem

func (h mcmfHeap) len() int { return len(h) }

// push inserts it and sifts it up to restore the heap invariant.
func (h *mcmfHeap) push(it mcmfItem) {
	s := append(*h, it)
	i := len(s) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if s[parent].dist <= s[i].dist {
			break
		}
		s[parent], s[i] = s[i], s[parent]
		i = parent
	}
	*h = s
}

// pop removes and returns the minimum-dist item, sifting the moved tail down.
// The caller must ensure the heap is non-empty.
func (h *mcmfHeap) pop() mcmfItem {
	s := *h
	n := len(s)
	top := s[0]
	s[0] = s[n-1]
	s = s[:n-1]
	i := 0
	for {
		l, r := 2*i+1, 2*i+2
		smallest := i
		if l < len(s) && s[l].dist < s[smallest].dist {
			smallest = l
		}
		if r < len(s) && s[r].dist < s[smallest].dist {
			smallest = r
		}
		if smallest == i {
			break
		}
		s[i], s[smallest] = s[smallest], s[i]
		i = smallest
	}
	*h = s
	return top
}
