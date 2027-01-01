package flow

import (
	"context"
	"math"
	"math/big"
)

// minCostFlowBig continues the successive shortest paths of [minCostFlow]
// from the current residual network of g and the totals reached so far, in
// arbitrary-precision arithmetic, for costs of any magnitude. Each shortest
// path is found by Bellman-Ford over all residual arcs, which needs no
// potentials; unreachable nodes are marked apart from the distances.
//
// It returns [ErrNegativeCycle] when a negative cycle is reachable from src,
// which can happen only before the first augmentation, and
// [ErrCapacityOverflow] when the minimum cost does not fit int64.
func minCostFlowBig(ctx context.Context, g *CostNetwork, src, sink, flow, cost int) (totalFlow, totalCost int, err error) {
	n := g.N()
	totalFlow = flow
	total := big.NewInt(int64(cost))
	limit := big.NewInt(math.MaxInt64)
	dist := make([]big.Int, n)
	reached := make([]bool, n)
	parentEdge := make([]int, n)
	var cand, amount big.Int
	for {
		clear(reached)
		reached[src] = true
		dist[src].SetInt64(0)
		for pass := 0; ; pass++ {
			if cerr := ctx.Err(); cerr != nil {
				if !total.IsInt64() { // only ever below the range, see the end of the loop
					return totalFlow, math.MinInt, cerr
				}
				return totalFlow, int(total.Int64()), cerr
			}
			changed := false
			for u := range n {
				if !reached[u] {
					continue
				}
				for _, e := range g.heads[u] {
					if g.cap[e] <= 0 {
						continue
					}
					v := g.edgeTo[e]
					cand.Add(&dist[u], g.arcCost(&amount, e))
					if !reached[v] || cand.Cmp(&dist[v]) < 0 {
						dist[v].Set(&cand)
						reached[v] = true
						parentEdge[v] = e
						changed = true
					}
				}
			}
			if !changed {
				break
			}
			if pass == n-1 {
				return 0, 0, ErrNegativeCycle
			}
		}
		if !reached[sink] {
			break
		}
		push := g.bottleneck(parentEdge, src, sink)
		g.augment(parentEdge, src, sink, push)
		totalFlow += push
		total.Add(total, amount.Mul(amount.SetInt64(int64(push)), &dist[sink]))
		// Successive path costs never decrease, so a total above the range
		// at a non-negative path cost cannot return into it.
		if dist[sink].Sign() >= 0 && total.Cmp(limit) > 0 {
			return 0, 0, ErrCapacityOverflow
		}
	}
	if !total.IsInt64() {
		return 0, 0, ErrCapacityOverflow
	}
	return totalFlow, int(total.Int64()), nil
}

// arcCost sets z to the cost of residual arc e and returns it. The cost of a
// reverse arc (odd e) is derived from its forward arc, because the stored
// negation of math.MinInt wraps.
func (g *CostNetwork) arcCost(z *big.Int, e int) *big.Int {
	z.SetInt64(int64(g.cost[e&^1]))
	if e&1 == 1 {
		z.Neg(z)
	}
	return z
}
