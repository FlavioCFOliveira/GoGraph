package analytics

import (
	"container/heap"
	"context"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/search/flow"
)

// flowCase is the flow problem a fixture defines: arc k has capacity
// int(W[k]) and cost 1 + mix(k) mod 10; the source is the live node of
// largest out-degree, the sink the other live node of largest in-degree
// (lowest id on ties).
type flowCase struct {
	src, sink int
	cap, cost []int
}

func flowCaseOf(g *csrfix.Graph) (*flowCase, error) {
	return csrfix.MemoOf(g, "analytics/flowcase", func() (*flowCase, error) {
		out, in := make([]int, g.N), make([]int, g.N)
		fc := &flowCase{src: -1, sink: -1, cap: make([]int, len(g.Src)), cost: make([]int, len(g.Src))}
		for k := range g.Src {
			out[g.Src[k]]++
			in[g.Dst[k]]++
			fc.cap[k] = int(g.W[k])
			fc.cost[k] = int(1 + csrfix.Mix(uint64(k))%10)
		}
		for _, v := range g.Live {
			if fc.src < 0 || out[v] > out[fc.src] {
				fc.src = csrfix.Int(v)
			}
		}
		for _, v := range g.Live {
			if csrfix.Int(v) != fc.src && (fc.sink < 0 || in[v] > in[fc.sink]) {
				fc.sink = csrfix.Int(v)
			}
		}
		if fc.src < 0 || fc.sink < 0 {
			return nil, fmt.Errorf("analytics: fixture %q has fewer than two live nodes", g.Spec.Name)
		}
		return fc, nil
	})
}

// residual is the arc-list residual graph of the references: arc 2k is arc k
// forward, 2k+1 its reverse.
type residual struct {
	head      []int
	next, to  []int
	cap, cost []int
}

func newResidual(g *csrfix.Graph, fc *flowCase) *residual {
	r := &residual{head: make([]int, g.N)}
	for i := range r.head {
		r.head[i] = -1
	}
	add := func(u, v, c, w int) {
		r.to = append(r.to, v)
		r.cap = append(r.cap, c)
		r.cost = append(r.cost, w)
		r.next = append(r.next, r.head[u])
		r.head[u] = len(r.to) - 1
	}
	for k := range g.Src {
		u, v := int(g.Src[k]), int(g.Dst[k]) //nolint:gosec // G115: ids < n
		add(u, v, fc.cap[k], fc.cost[k])
		add(v, u, 0, -fc.cost[k])
	}
	return r
}

// maxFlowRef is Edmonds-Karp over the residual arc list; it also returns the
// capacity of the minimum cut (S = nodes reachable from src in the final
// residual graph), which must equal the flow.
func maxFlowRef(g *csrfix.Graph, fc *flowCase) (flowV, cut int) {
	r := newResidual(g, fc)
	for {
		via := make([]int, g.N)
		for i := range via {
			via[i] = -2
		}
		via[fc.src] = -1
		q := []int{fc.src}
		for h := 0; h < len(q) && via[fc.sink] == -2; h++ {
			u := q[h]
			for e := r.head[u]; e >= 0; e = r.next[e] {
				if v := r.to[e]; r.cap[e] > 0 && via[v] == -2 {
					via[v] = e
					q = append(q, v)
				}
			}
		}
		if via[fc.sink] == -2 {
			for k := range g.Src {
				if via[g.Src[k]] != -2 && via[g.Dst[k]] == -2 {
					cut += fc.cap[k]
				}
			}
			return flowV, cut
		}
		b := math.MaxInt
		for v := fc.sink; v != fc.src; v = r.to[via[v]^1] {
			b = min(b, r.cap[via[v]])
		}
		for v := fc.sink; v != fc.src; v = r.to[via[v]^1] {
			r.cap[via[v]] -= b
			r.cap[via[v]^1] += b
		}
		flowV += b
	}
}

type pq []heapEntry

type heapEntry struct{ v, d int }

func (h pq) Len() int           { return len(h) }
func (h pq) Less(i, j int) bool { return h[i].d < h[j].d }
func (h pq) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *pq) Push(x any)        { *h = append(*h, x.(heapEntry)) } //nolint:forcetypeassert // only heapEntry is pushed
func (h *pq) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// minCostRef is successive shortest paths with Dijkstra over reduced costs
// (Johnson potentials; every original cost is positive, so zero potentials
// start valid).
func minCostRef(g *csrfix.Graph, fc *flowCase) (flowV, costV int) {
	r := newResidual(g, fc)
	pot := make([]int, g.N)
	const inf = math.MaxInt / 4
	for {
		dist := make([]int, g.N)
		via := make([]int, g.N)
		for i := range dist {
			dist[i], via[i] = inf, -1
		}
		dist[fc.src] = 0
		h := &pq{{v: fc.src}}
		for h.Len() > 0 {
			it := heap.Pop(h).(heapEntry) //nolint:forcetypeassert // only heapEntry is pushed
			if it.d > dist[it.v] {
				continue
			}
			for e := r.head[it.v]; e >= 0; e = r.next[e] {
				v := r.to[e]
				if r.cap[e] == 0 {
					continue
				}
				if nd := it.d + r.cost[e] + pot[it.v] - pot[v]; nd < dist[v] {
					dist[v], via[v] = nd, e
					heap.Push(h, heapEntry{v: v, d: nd})
				}
			}
		}
		if dist[fc.sink] == inf {
			return flowV, costV
		}
		for v := range pot {
			if dist[v] < inf {
				pot[v] += dist[v]
			}
		}
		b := math.MaxInt
		for v := fc.sink; v != fc.src; v = r.to[via[v]^1] {
			b = min(b, r.cap[via[v]])
		}
		for v := fc.sink; v != fc.src; v = r.to[via[v]^1] {
			r.cap[via[v]] -= b
			r.cap[via[v]^1] += b
			costV += b * r.cost[via[v]]
		}
		flowV += b
	}
}

// flowKernel measures one max-flow algorithm; the network is rebuilt in
// Prepare (unmeasured) because every run consumes its residual capacities.
func flowKernel(algo string) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var fc *flowCase
		var net *flow.Network
		var cnet *flow.CostNetwork
		var got, gotCost int
		// The algorithm is chosen here, once: Run calls it and nothing else.
		var run func(ctx context.Context) error
		switch algo {
		case "dinic":
			run = func(ctx context.Context) (err error) {
				got, err = flow.MaxFlowCtx(ctx, net, fc.src, fc.sink)
				return err
			}
		case "edmonds-karp":
			run = func(ctx context.Context) (err error) {
				got, err = flow.EdmondsKarpCtx(ctx, net, fc.src, fc.sink)
				return err
			}
		case "push-relabel":
			run = func(ctx context.Context) (err error) {
				got, err = flow.PushRelabelMaxFlowCtx(ctx, net, fc.src, fc.sink)
				return err
			}
		default:
			run = func(ctx context.Context) (err error) {
				got, gotCost, err = flow.MinCostMaxFlowCtx(ctx, cnet, fc.src, fc.sink)
				return err
			}
		}
		return csrfix.Kernel{
			Prepare: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query) error {
				var err error
				if fc, err = flowCaseOf(g); err != nil {
					return err
				}
				got, gotCost = 0, 0
				if algo == "min-cost" {
					cnet = flow.NewCostNetwork(g.N)
					for k := range g.Src {
						cnet.AddCostEdge(int(g.Src[k]), int(g.Dst[k]), fc.cap[k], fc.cost[k]) //nolint:gosec // G115: ids < n
					}
					return nil
				}
				net = flow.NewNetwork(g.N)
				for k := range g.Src {
					net.AddEdge(int(g.Src[k]), int(g.Dst[k]), fc.cap[k]) //nolint:gosec // G115: ids < n
				}
				return nil
			},
			Run: func(ctx context.Context, _ *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				return perf.Result{Count: 1}, run(ctx)
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 {
				return csrfix.Fold(csrfix.Fold(0, uint64(got)), uint64(gotCost)) //nolint:gosec // G115: flow, cost >= 0
			},
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
				type ref struct{ flow, cut, mcFlow, mcCost int }
				want, err := csrfix.MemoOf(g, "analytics/flowref", func() (ref, error) {
					f, c := maxFlowRef(g, fc)
					mf, mc := minCostRef(g, fc)
					return ref{f, c, mf, mc}, nil
				})
				if err != nil {
					return err
				}
				if want.flow != want.cut || want.mcFlow != want.flow {
					return fmt.Errorf("reference inconsistent: flow %d, cut %d, min-cost flow %d", want.flow, want.cut, want.mcFlow)
				}
				if got != want.flow {
					return fmt.Errorf("%s flow %d, reference max flow = min cut = %d", algo, got, want.flow)
				}
				if algo == "min-cost" && gotCost != want.mcCost {
					return fmt.Errorf("min-cost flow costs %d, reference %d", gotCost, want.mcCost)
				}
				return nil
			},
		}, nil
	}
}
