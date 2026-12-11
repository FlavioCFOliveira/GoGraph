// Package analytics is the benchmark task family of GoGraph's graph analytics:
// centrality (search/centrality), community detection (search/community) and
// network flow (search/flow). Scripts live under bench/perf/scripts/analytics.
//
// Responsibility: measure each algorithm over a deterministic fixture and
// verify every result in Teardown against a reference (Lucene §11 #19), with
// numeric tolerances stated where the output is a float vector:
//
//   - PageRank: L1 distance to a float64 power iteration run to 1e-14 is at
//     most 10 × the tolerance passed to PageRank.
//   - Personalised push PageRank: L1 distance to the personalised power
//     iteration is at most ε·(arcs + nodes), the residual mass the push
//     algorithm may leave behind.
//   - Katz and eigenvector: L1 distance to the same iteration run to 1e-14 is
//     at most 10 × nodes × tolerance (the stopping threshold they apply).
//   - Betweenness (unweighted and weighted), closeness and harmonic: every
//     score within 1e-9 relative of a naive all-pairs computation.
//   - Leiden and label propagation: a valid partition (Leiden communities
//     connected); determinism for a fixed seed is the two-run gate.
//   - Max flow (Dinic), Edmonds-Karp and push-relabel agree with a reference
//     Edmonds-Karp and with the capacity of the minimum cut it exposes;
//     min-cost max flow matches a successive-shortest-path reference.
//
// Result-quality measures (modularity, PageRank error; rmp #3257) are out of
// scope; every kernel keeps its last output on the fixture
// (csrfix.Graph.SetResult under the task name) so those measures can read it.
//
// Concurrency: task instances are per worker (perf.Task); fixtures are
// immutable and shared (csrfix.Graph), their result map mutex-guarded.
package analytics

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// Fixture names the flow kernels read by default; a script opens it with
// AnalyticsGraph(name: "flow", …).
const flowGraph = "flow"

var (
	cpkgs = []string{"search/centrality", "graph/csr"}
	mpkgs = []string{"search/community", "graph/csr"}
	fpkgs = []string{"search/flow"}

	workersParam = perf.ParamSpec{Name: "workers", Kind: perf.KindInt, Default: "4", Doc: "worker goroutines of the parallel form"}
	tolParam     = perf.ParamSpec{Name: "tolerance", Kind: perf.KindFloat, Default: "1e-6", Doc: "convergence tolerance"}
)

// Register declares the analytics property analytics.iters and task types: AnalyticsGraph, AnalyticsSources,
// PageRank, PersonalisedPushPageRank, Betweenness, BetweennessParallel,
// WeightedBetweenness, Closeness, Harmonic, Eigenvector, Katz, Leiden,
// LabelPropagation, MaxFlow, EdmondsKarp, PushRelabelMaxFlow and
// MinCostMaxFlow.
func Register(reg *perf.Registry) error {
	f := csrfix.NewFamily("analytics", "Analytics")
	algo := func(a *csrfix.Algo) error { return f.RegisterAlgo(reg, a) }
	return errors.Join(
		f.Register(reg, csrfix.GenRMAT),
		algo(&csrfix.Algo{Name: "PageRank", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: pageRankKernel,
			Params: []perf.ParamSpec{tolParam, {Name: "damping", Kind: perf.KindFloat, Default: "0.85", Doc: "damping factor"}}}),
		algo(&csrfix.Algo{Name: "PersonalisedPushPageRank", Unit: "query", Packages: cpkgs, Graph: csrfix.GenRMAT, Sources: true, New: pprKernel,
			Params: []perf.ParamSpec{{Name: "epsilon", Kind: perf.KindFloat, Default: "1e-6", Doc: "push threshold"}}}),
		algo(&csrfix.Algo{Name: "Betweenness", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: betweennessKernel("serial")}),
		algo(&csrfix.Algo{Name: "BetweennessParallel", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: betweennessKernel("parallel"),
			Params: []perf.ParamSpec{workersParam}}),
		algo(&csrfix.Algo{Name: "WeightedBetweenness", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: betweennessKernel("weighted")}),
		algo(&csrfix.Algo{Name: "Closeness", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: distanceKernel(false)}),
		algo(&csrfix.Algo{Name: "Harmonic", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: distanceKernel(true)}),
		algo(&csrfix.Algo{Name: "Eigenvector", Unit: "node", Packages: cpkgs, Graph: csrfix.GenSimple, New: spectralKernel(false),
			Params: []perf.ParamSpec{tolParam}}),
		algo(&csrfix.Algo{Name: "Katz", Unit: "node", Packages: cpkgs, Graph: csrfix.GenRMAT, New: spectralKernel(true),
			Params: []perf.ParamSpec{tolParam}}),
		algo(&csrfix.Algo{Name: "Leiden", Unit: "node", Packages: mpkgs, Graph: csrfix.GenSimple, New: communityKernel(true)}),
		algo(&csrfix.Algo{Name: "LabelPropagation", Unit: "node", Packages: mpkgs, Graph: csrfix.GenSimple, New: communityKernel(false)}),
		algo(&csrfix.Algo{Name: "MaxFlow", Unit: "query", Packages: fpkgs, Graph: flowGraph, New: flowKernel("dinic")}),
		algo(&csrfix.Algo{Name: "EdmondsKarp", Unit: "query", Packages: fpkgs, Graph: flowGraph, New: flowKernel("edmonds-karp")}),
		algo(&csrfix.Algo{Name: "PushRelabelMaxFlow", Unit: "query", Packages: fpkgs, Graph: flowGraph, New: flowKernel("push-relabel")}),
		algo(&csrfix.Algo{Name: "MinCostMaxFlow", Unit: "query", Packages: fpkgs, Graph: flowGraph, New: flowKernel("min-cost")}),
	)
}

// floatsDigest hashes a float vector bit for bit.
func floatsDigest(xs []float64) uint64 {
	var h uint64
	for _, x := range xs {
		h = csrfix.Fold(h, math.Float64bits(x+0))
	}
	return h
}

// l1 returns Σ|a[i]-b[i]|; a shorter slice reads as zeros.
func l1(a, b []float64) float64 {
	var s float64
	for i := range max(len(a), len(b)) {
		var x, y float64
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		s += math.Abs(x - y)
	}
	return s
}

// within reports whether every got[i] is within rel·max(1, |want[i]|).
func within(got, want []float64, rel float64) error {
	if len(got) != len(want) {
		return fmt.Errorf("%d scores, reference %d", len(got), len(want))
	}
	for i := range got {
		if math.Abs(got[i]-want[i]) > rel*math.Max(1, math.Abs(want[i])) {
			return fmt.Errorf("node %d scores %.17g, reference %.17g", i, got[i], want[i])
		}
	}
	return nil
}

// outDeg returns every node's out-degree (parallel arcs and loops counted).
func outDeg(g *csrfix.Graph) []int {
	d := make([]int, g.N)
	for _, s := range g.Src {
		d[s]++
	}
	return d
}

// pageRankRef is the power iteration PageRank documents: uniform start over
// live nodes, dangling mass redistributed uniformly over live nodes, run until
// the L1 change is below 1e-14 (or 100 000 iterations).
func pageRankRef(g *csrfix.Graph, damping float64) []float64 {
	live := g.LiveMask()
	n := float64(len(g.Live))
	deg := outDeg(g)
	cur := make([]float64, g.N)
	for _, v := range g.Live {
		cur[v] = 1 / n
	}
	next := make([]float64, g.N)
	for range 100_000 {
		var dangling float64
		for v, ok := range live {
			if ok && deg[v] == 0 {
				dangling += cur[v]
			}
		}
		base := (1-damping)/n + damping*dangling/n
		for v := range next {
			next[v] = 0
			if live[v] {
				next[v] = base
			}
		}
		for k := range g.Src {
			next[g.Dst[k]] += damping * cur[g.Src[k]] / float64(deg[g.Src[k]])
		}
		delta := l1(next, cur)
		cur, next = next, cur
		if delta < 1e-14 {
			break
		}
	}
	return cur
}

func pageRankKernel(p perf.Params) (csrfix.Kernel, error) {
	tol, err1 := p.Float("tolerance")
	damping, err2 := p.Float("damping")
	if err := errors.Join(err1, err2); err != nil {
		return csrfix.Kernel{}, err
	}
	var ranks []float64
	var it int
	opts := centrality.DefaultPageRankOptions()
	opts.Tolerance, opts.Damping = tol, damping
	return csrfix.Kernel{
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			ranks, it, err = centrality.PageRankCtx(ctx, g.C, opts)
			return perf.Result{Count: int64(len(g.Live))}, err
		},
		Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 {
			return csrfix.Fold(floatsDigest(ranks), uint64(it)) //nolint:gosec // G115: it >= 0
		},
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
			g.SetResult("PageRank", ranks)
			ref, err := csrfix.MemoOf(g, fmt.Sprintf("analytics/pagerank/%g", damping), func() ([]float64, error) {
				return pageRankRef(g, damping), nil
			})
			if err != nil {
				return err
			}
			if d := l1(ranks, ref); d > 10*tol {
				return fmt.Errorf("PageRank L1 distance to the reference %.3g > 10 × tolerance %.3g", d, tol)
			}
			return nil
		},
	}, nil
}

// pprRef is the personalised PageRank fixed point the push algorithm
// approximates: p = (1-d)·e_src + d·(Mᵀp + dangling(p)·e_src), iterated to an
// L1 change below 1e-15.
func pprRef(g *csrfix.Graph, src graph.NodeID, damping float64) []float64 {
	deg := outDeg(g)
	cur := make([]float64, g.N)
	cur[src] = 1
	next := make([]float64, g.N)
	for range 100_000 {
		clear(next)
		next[src] = 1 - damping
		for v, d := range deg {
			if d == 0 {
				next[src] += damping * cur[v]
			}
		}
		for k := range g.Src {
			next[g.Dst[k]] += damping * cur[g.Src[k]] / float64(deg[g.Src[k]])
		}
		delta := l1(next, cur)
		cur, next = next, cur
		if delta < 1e-15 {
			break
		}
	}
	return cur
}

func pprKernel(p perf.Params) (csrfix.Kernel, error) {
	eps, err := p.Float("epsilon")
	if err != nil {
		return csrfix.Kernel{}, err
	}
	var ranks []float64
	opts := centrality.DefaultPPRPushOptions()
	opts.Epsilon = eps
	return csrfix.Kernel{
		Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
			var err error
			ranks, err = centrality.PersonalisedPushPageRankCtx(ctx, g.C, q.Src, opts)
			return perf.Result{Count: 1}, err
		},
		Digest: func(_ *csrfix.Graph, q csrfix.Query, _ perf.Result) uint64 {
			return csrfix.Fold(floatsDigest(ranks), uint64(q.Src))
		},
		Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, _ perf.Result) error {
			g.SetResult("PersonalisedPushPageRank", ranks)
			ref := pprRef(g, q.Src, opts.Damping)
			bound := eps*float64(len(g.Src)+g.N) + 1e-12
			if d := l1(ranks, ref); d > bound {
				return fmt.Errorf("PPR L1 distance to the reference %.3g > ε·(arcs+nodes) = %.3g", d, bound)
			}
			return nil
		},
	}, nil
}

// betweennessRef is the textbook definition over all ordered pairs:
// BC(v) = Σ σ_st(v)/σ_st with σ_st(v) = σ_sv·σ_vt when d(s,v)+d(v,t) = d(s,t).
// Path counts σ count parallel arcs as distinct paths, as Brandes does.
func betweennessRef(g *csrfix.Graph, weighted bool) []float64 {
	n := g.N
	a := g.RefAdj()
	dist := make([][]float64, n)
	sigma := make([][]float64, n)
	for s := range n {
		var d []float64
		if weighted {
			d = a.Dijkstra(graph.NodeID(s))
		} else {
			d = make([]float64, n)
			for i, x := range a.BFSDepths(graph.NodeID(s)) {
				d[i] = math.Inf(1)
				if x >= 0 {
					d[i] = float64(x)
				}
			}
		}
		// σ in non-decreasing distance order: every arc u→v on a shortest
		// path has d[u] < d[v] (weights >= 1), so nodes sorted by d suffice.
		order := make([]int, 0, n)
		for v := range n {
			if !math.IsInf(d[v], 1) {
				order = append(order, v)
			}
		}
		sortByDist(order, d)
		sg := make([]float64, n)
		sg[s] = 1
		for _, u := range order {
			for k := a.Off[u]; k < a.Off[u+1]; k++ {
				if v := a.To[k]; d[u]+arcW(a, k, weighted) == d[v] && v != u {
					sg[v] += sg[u]
				}
			}
		}
		dist[s], sigma[s] = d, sg
	}
	bc := make([]float64, n)
	for s := range n {
		for t := range n {
			if s == t || math.IsInf(dist[s][t], 1) {
				continue
			}
			for v := range n {
				if v == s || v == t {
					continue
				}
				if dist[s][v]+dist[v][t] == dist[s][t] {
					bc[v] += sigma[s][v] * sigma[v][t] / sigma[s][t]
				}
			}
		}
	}
	return bc
}

// arcW is arc k's length: its weight, or 1 for hop distance.
func arcW(a *csrfix.Adj, k int, weighted bool) float64 {
	if weighted {
		return a.W[k]
	}
	return 1
}

func sortByDist(order []int, d []float64) {
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && d[order[j]] < d[order[j-1]]; j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}
}

func betweennessKernel(form string) func(perf.Params) (csrfix.Kernel, error) {
	return func(p perf.Params) (csrfix.Kernel, error) {
		workers := int64(1)
		if form == "parallel" {
			var err error
			if workers, err = p.Int("workers"); err != nil {
				return csrfix.Kernel{}, err
			}
			if workers < 1 {
				return csrfix.Kernel{}, errors.New("analytics: BetweennessParallel needs workers >= 1")
			}
		}
		var bc []float64
		return csrfix.Kernel{
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				switch form {
				case "serial":
					bc, err = centrality.BetweennessCtx(ctx, g.C)
				case "parallel":
					bc, err = centrality.BetweennessParallelCtx(ctx, g.C, int(workers))
				default:
					bc, err = centrality.WeightedBetweennessCtx(ctx, g.C)
				}
				return perf.Result{Count: int64(len(g.Live))}, err
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return floatsDigest(bc) },
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
				name := map[string]string{"serial": "Betweenness", "parallel": "BetweennessParallel", "weighted": "WeightedBetweenness"}[form]
				g.SetResult(name, bc)
				if g.N > csrfix.CubicLimit {
					return nil
				}
				weighted := form == "weighted"
				ref, err := csrfix.MemoOf(g, fmt.Sprintf("analytics/betweenness/%t", weighted), func() ([]float64, error) {
					return betweennessRef(g, weighted), nil
				})
				if err != nil {
					return err
				}
				return within(bc, ref, 1e-9)
			},
		}, nil
	}
}

func distanceKernel(harmonic bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var out []float64
		name := "Closeness"
		if harmonic {
			name = "Harmonic"
		}
		return csrfix.Kernel{
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				if harmonic {
					out, err = centrality.HarmonicCtx(ctx, g.C)
				} else {
					out, err = centrality.ClosenessCtx(ctx, g.C)
				}
				return perf.Result{Count: int64(len(g.Live))}, err
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return floatsDigest(out) },
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
				g.SetResult(name, out)
				if g.N > csrfix.QuadraticLimit {
					return nil
				}
				ref, err := csrfix.MemoOf(g, "analytics/"+name, func() ([]float64, error) {
					// Wasserman-Faust closeness r/(n-1) · r/Σd and harmonic Σ(1/d)/(n-1),
					// over out-distances from every node with an out-arc; n = live nodes.
					a := g.RefAdj()
					n := float64(len(g.Live))
					ref := make([]float64, g.N)
					for s := range g.N {
						if a.Off[s] == a.Off[s+1] || n <= 1 {
							continue
						}
						var reach, sum, inv float64
						for v, d := range a.BFSDepths(graph.NodeID(s)) {
							if d > 0 && v != s {
								reach++
								sum += float64(d)
								inv += 1 / float64(d)
							}
						}
						switch {
						case harmonic:
							ref[s] = inv / (n - 1)
						case reach > 0:
							ref[s] = (reach / (n - 1)) * (reach / sum)
						}
					}
					return ref, nil
				})
				if err != nil {
					return err
				}
				return within(out, ref, 1e-9)
			},
		}, nil
	}
}

// spectralRef iterates Katz (x ← β·live + α·Aᵀx, then L2-normalised) or the
// shifted eigenvector power method (x ← (I + Aᵀ)x / ‖·‖₂) to an L1 change
// below 1e-14.
func spectralRef(g *csrfix.Graph, katz bool) []float64 {
	live := g.LiveMask()
	cur := make([]float64, g.N)
	next := make([]float64, g.N)
	alpha, beta := 0.0, 1.0
	if katz {
		in := make([]int, g.N)
		for _, d := range g.Dst {
			in[d]++
		}
		maxIn := 0
		for _, d := range in {
			maxIn = max(maxIn, d)
		}
		alpha = 0.85 / float64(1+maxIn)
	}
	for v, ok := range live {
		if ok {
			cur[v] = beta
			if !katz {
				cur[v] = 1 / math.Sqrt(float64(len(g.Live)))
			}
		}
	}
	norm := func(x []float64) {
		var s float64
		for _, v := range x {
			s += v * v
		}
		s = math.Sqrt(s)
		for i := range x {
			x[i] /= s
		}
	}
	for range 1_000_000 {
		for v := range next {
			next[v] = 0
			switch {
			case katz && live[v]:
				next[v] = beta
			case !katz:
				next[v] = cur[v]
			}
		}
		for k := range g.Src {
			if katz {
				next[g.Dst[k]] += alpha * cur[g.Src[k]]
			} else {
				next[g.Dst[k]] += cur[g.Src[k]]
			}
		}
		if !katz {
			norm(next)
		}
		delta := l1(next, cur)
		cur, next = next, cur
		if delta < 1e-14 {
			break
		}
	}
	if katz {
		norm(cur)
	}
	return cur
}

func spectralKernel(katz bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(p perf.Params) (csrfix.Kernel, error) {
		tol, err := p.Float("tolerance")
		if err != nil {
			return csrfix.Kernel{}, err
		}
		name := "Eigenvector"
		if katz {
			name = "Katz"
		}
		var out []float64
		var it int
		// The options are built here, once: Run calls the kernel and nothing
		// else.
		ko := centrality.DefaultKatzOptions()
		ko.Tolerance = tol
		eo := centrality.DefaultEigenvectorOptions()
		eo.Tolerance = tol
		return csrfix.Kernel{
			Views: csrfix.ViewSym.If(!katz),
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				if katz {
					out, it, err = centrality.KatzCtx(ctx, g.C, ko)
				} else {
					out, it, err = centrality.EigenvectorCtx(ctx, g.Sym(), eo)
				}
				return perf.Result{Count: int64(len(g.Live))}, err
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 {
				return csrfix.Fold(floatsDigest(out), uint64(it)) //nolint:gosec // G115: it >= 0
			},
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
				g.SetResult(name, out)
				ref, err := csrfix.MemoOf(g, "analytics/"+name, func() ([]float64, error) {
					if katz {
						return spectralRef(g, true), nil
					}
					// The eigenvector kernel reads the symmetric projection.
					sym := &csrfix.Graph{N: g.N, Live: g.Live}
					a := g.RefSym()
					for u := range a.N {
						for k := a.Off[u]; k < a.Off[u+1]; k++ {
							sym.Src = append(sym.Src, graph.NodeID(u))
							sym.Dst = append(sym.Dst, graph.NodeID(a.To[k])) //nolint:gosec // G115: ids >= 0
						}
					}
					return spectralRef(sym, false), nil
				})
				if err != nil {
					return err
				}
				bound := 10 * float64(len(g.Live)) * tol
				if d := l1(out, ref); d > bound {
					return fmt.Errorf("%s L1 distance to the reference %.3g > 10 × nodes × tolerance = %.3g", name, d, bound)
				}
				return nil
			},
		}, nil
	}
}

func communityKernel(leiden bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var part community.Partition
		name := "LabelPropagation"
		if leiden {
			name = "Leiden"
		}
		return csrfix.Kernel{
			Views: csrfix.ViewSym,
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				if leiden {
					part, err = community.LeidenCtx(ctx, g.Sym(), community.DefaultLeidenOptions())
				} else {
					part, err = community.LabelPropagationCtx(ctx, g.Sym(), community.DefaultLabelPropagationOptions())
				}
				return perf.Result{Count: int64(len(g.Live))}, err
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 {
				h := csrfix.Fold(0, uint64(part.NumCommunities)) //nolint:gosec // G115: count >= 0
				for _, c := range part.Community {
					h = csrfix.Fold(h, uint64(int64(c))) //nolint:gosec // G115: bit pattern
				}
				return h
			},
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
				g.SetResult(name, part)
				live := g.LiveMask()
				if len(part.Community) != g.N {
					return fmt.Errorf("%d labels for %d node ids", len(part.Community), g.N)
				}
				size := make([]int, part.NumCommunities)
				for v, c := range part.Community {
					switch {
					case !live[v] && c != -1:
						return fmt.Errorf("non-live node %d labelled %d", v, c)
					case live[v] && (c < 0 || c >= part.NumCommunities):
						return fmt.Errorf("live node %d labelled %d outside [0, %d)", v, c, part.NumCommunities)
					case live[v]:
						size[c]++
					}
				}
				for c, s := range size {
					if s == 0 {
						return fmt.Errorf("community %d is empty", c)
					}
				}
				if !leiden {
					return nil
				}
				// Leiden guarantees internally connected communities.
				a := g.RefSym()
				seen := make([]bool, g.N)
				for s := range g.N {
					c := part.Community[s]
					if c < 0 || seen[s] {
						continue
					}
					if size[c] < 0 {
						return fmt.Errorf("community %d is not connected", c)
					}
					seen[s] = true
					q := []int{s}
					for h := 0; h < len(q); h++ {
						u := q[h]
						for k := a.Off[u]; k < a.Off[u+1]; k++ {
							if w := a.To[k]; !seen[w] && part.Community[w] == c {
								seen[w] = true
								q = append(q, w)
							}
						}
					}
					if len(q) != size[c] {
						return fmt.Errorf("community %d is not connected (%d of %d nodes reachable)", c, len(q), size[c])
					}
					size[c] = -1
				}
				return nil
			},
		}, nil
	}
}
