// Package paths is the benchmark task family of GoGraph's traversal and
// shortest-path algorithms (package search): BFS, direction-optimising BFS,
// bidirectional BFS, DFS, Dijkstra, bidirectional Dijkstra, A*, Bellman-Ford,
// the k-shortest-path enumerators, all-pairs shortest paths and the diameter.
// Scripts live under bench/perf/scripts/paths.
//
// Responsibility: measure each kernel over a deterministic CSR fixture with
// sources drawn from a feed partitioned by worker index (Lucene §11 #14), and
// verify every result in Teardown against an independent reference (Lucene
// §11 #19): FIFO BFS, binary-heap Dijkstra, edge-list Bellman-Ford and dense
// Floyd-Warshall from bench/perf/tasks/graphcore/csrfix and this package.
// Structural algorithms belong to the structure family; centrality,
// community and flow to the analytics family.
//
// Digests include the query (source, target), so the multiset of per-execution
// digests of a block does not depend on its width: widths 1×64 and 64×1 draw
// the same 64 sources.
//
// Concurrency: task instances are per worker (perf.Task) and own their scratch
// buffers; fixtures are immutable and shared (csrfix.Graph).
package paths

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

var pkgs = []string{"search", "graph/csr"}

// Register declares the paths property paths.iters and task
// types: PathsGraph, PathsSources, BFS, BFSDirectionOpt, BiBFS, DFS, Dijkstra,
// BidirectionalDijkstra, AStar, BellmanFord, YenK, APSP and Diameter.
func Register(reg *perf.Registry) error {
	f := csrfix.NewFamily("paths", "Paths")
	return errors.Join(
		f.Register(reg, csrfix.GenRMAT),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "BFS", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, Sources: true, New: bfsKernel(false)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "BFSDirectionOpt", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, Sources: true, New: bfsKernel(true)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "BiBFS", Unit: "query", Packages: pkgs, Graph: csrfix.GenRMAT, Sources: true, New: biBFSKernel}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "DFS", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, Sources: true, New: dfsKernel}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "Dijkstra", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, Sources: true, New: sssKernel(false)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "BellmanFord", Unit: "node", Packages: pkgs, Graph: csrfix.GenNegDAG, Sources: true, New: sssKernel(true)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "BidirectionalDijkstra", Unit: "query", Packages: pkgs, Graph: csrfix.GenRMAT, Sources: true, New: pairKernel(false)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "AStar", Unit: "query", Packages: pkgs, Graph: csrfix.GenGrid, Sources: true, New: pairKernel(true)}),
		f.RegisterAlgo(reg, &csrfix.Algo{
			Name: "YenK", Unit: "path", Packages: pkgs, Graph: csrfix.GenGrid, Sources: true, New: yenKernel,
			Params: []perf.ParamSpec{
				{Name: "k", Kind: perf.KindInt, Default: "4", Doc: "paths per query"},
				{Name: "impl", Kind: perf.KindString, Default: "yen", Doc: "yen (YenKShortest) or loopless (KShortestPathsLoopless)"},
			},
		}),
		f.RegisterAlgo(reg, &csrfix.Algo{
			Name: "APSP", Unit: "pair", Packages: pkgs, Graph: "apsp", New: apspKernel,
			Params: []perf.ParamSpec{
				{Name: "impl", Kind: perf.KindString, Default: "dijkstra", Doc: "dijkstra, floyd, floyd-par, johnson or johnson-par"},
				{Name: "workers", Kind: perf.KindInt, Default: "4", Doc: "worker goroutines of the parallel forms"},
			},
		}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "Diameter", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, New: diameterKernel}),
	)
}

// pairDigest folds a query and its scalar answer.
func pairDigest(q csrfix.Query, v uint64) uint64 {
	return csrfix.Fold(csrfix.Fold(csrfix.Fold(0, uint64(q.Src)), uint64(q.Dst)), v)
}

// countDigest folds a query's source and the count of units its traversal
// visited: the recorded digest of a kernel whose visitor only counts.
func countDigest(q csrfix.Query, n int64) uint64 {
	return csrfix.Fold(csrfix.Fold(0, uint64(q.Src)), uint64(n)) //nolint:gosec // G115: n >= 0
}

// reached returns how many entries of a reference depth vector are reached.
func reached(d []int32) int64 {
	var n int64
	for _, x := range d {
		if x >= 0 {
			n++
		}
	}
	return n
}

// bfsKernel is BFS (BFSCtx) or direction-optimising BFS
// (BFSDirectionOptCtx). The measured visitor only counts the nodes it is
// given; the count is checked against the reference in Teardown, and the
// depth of every node, which a re-run of the same kernel records, only in a
// serial block (Kernel.SerialCheck).
func bfsKernel(directionOpt bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var n int64
		visit := func(graph.NodeID, int) bool {
			n++
			return true
		}
		bfs := func(ctx context.Context, g *csrfix.Graph, src graph.NodeID, f func(graph.NodeID, int) bool) error {
			if directionOpt {
				return search.BFSDirectionOptCtx(ctx, g.Sym(), src, f)
			}
			return search.BFSCtx(ctx, g.C, src, f)
		}
		ref := func(g *csrfix.Graph) *csrfix.Adj {
			if directionOpt {
				return g.RefSym()
			}
			return g.RefAdj()
		}
		var depth []int32
		return csrfix.Kernel{
			Views:   csrfix.ViewSym.If(directionOpt),
			Prepare: func(context.Context, *csrfix.Graph, csrfix.Query) error { n = 0; return nil },
			Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
				err := bfs(ctx, g, q.Src, visit)
				return perf.Result{Count: n}, err
			},
			Digest: func(_ *csrfix.Graph, q csrfix.Query, res perf.Result) uint64 { return countDigest(q, res.Count) },
			Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
				return csrfix.Expect(res, countDigest(q, reached(ref(g).BFSDepths(q.Src))))
			},
			SerialCheck: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query, _ perf.Result) error {
				if len(depth) != g.N {
					depth = make([]int32, g.N)
				}
				for i := range depth {
					depth[i] = -1
				}
				if err := bfs(ctx, g, q.Src, func(v graph.NodeID, d int) bool {
					depth[v] = int32(d) //nolint:gosec // G115: depth < n
					return true
				}); err != nil {
					return err
				}
				if got, want := csrfix.DepthDigest(q.Src, depth), csrfix.DepthDigest(q.Src, ref(g).BFSDepths(q.Src)); got != want {
					return fmt.Errorf("depth digest %#x, reference %#x", got, want)
				}
				return nil
			},
		}, nil
	}
}

// validPath reports whether p is a walk src→…→dst over arcs of a.
func validPath(a *csrfix.Adj, p []graph.NodeID, q csrfix.Query) error {
	if len(p) == 0 || p[0] != q.Src || p[len(p)-1] != q.Dst {
		return fmt.Errorf("path %v does not run %d→%d", p, q.Src, q.Dst)
	}
	for i := 1; i < len(p); i++ {
		u, v := int(p[i-1]), int(p[i]) //nolint:gosec // G115: ids < n
		if !slices.Contains(a.To[a.Off[u]:a.Off[u+1]], v) {
			return fmt.Errorf("path step %d→%d is not an arc", u, v)
		}
	}
	return nil
}

// minArc returns the smallest weight of the arcs u→v of a (+Inf: none).
func minArc(a *csrfix.Adj, u, v int) float64 {
	best := math.Inf(1)
	for k := a.Off[u]; k < a.Off[u+1]; k++ {
		if a.To[k] == v {
			best = min(best, a.W[k])
		}
	}
	return best
}

// pathCost is the cost of p over the cheapest parallel arc of every step.
func pathCost(a *csrfix.Adj, p []graph.NodeID) float64 {
	var c float64
	for i := 1; i < len(p); i++ {
		c += minArc(a, int(p[i-1]), int(p[i])) //nolint:gosec // G115: ids < n
	}
	return c
}

func biBFSKernel(perf.Params) (csrfix.Kernel, error) {
	var path []graph.NodeID
	return csrfix.Kernel{
		Views: csrfix.ViewSym,
		Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
			var err error
			if path, err = search.BiBFSCtx(ctx, g.Sym(), q.Src, q.Dst); err != nil && errors.Is(err, search.ErrNoPath) {
				path, err = nil, nil // unreachable: an answer, not a failure
			}
			return perf.Result{Count: 1}, err
		},
		Digest: func(_ *csrfix.Graph, q csrfix.Query, _ perf.Result) uint64 {
			if path == nil {
				return pairDigest(q, math.MaxUint64)
			}
			return pairDigest(q, uint64(len(path)-1)) //nolint:gosec // G115: hops >= 0
		},
		Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
			d := g.RefSym().BFSDepths(q.Src)[q.Dst]
			want := uint64(math.MaxUint64)
			if d >= 0 {
				want = uint64(d)
				if err := validPath(g.RefSym(), path, q); err != nil {
					return err
				}
			}
			return csrfix.Expect(res, pairDigest(q, want))
		},
	}, nil
}

// reachDigest hashes the set of reached nodes, seeded with the source.
func reachDigest(src graph.NodeID, seen []bool) uint64 {
	h := csrfix.Fold(0, uint64(src))
	for i, s := range seen {
		if s {
			h = csrfix.Fold(h, uint64(i))
		}
	}
	return h
}

// dfsKernel is DFS (DFSCtx). The measured visitor only counts; the count is
// checked against the reference in Teardown, and the reached set, which a
// re-run of the same kernel records, only in a serial block
// (Kernel.SerialCheck).
func dfsKernel(perf.Params) (csrfix.Kernel, error) {
	var n int64
	visit := func(graph.NodeID, int) bool {
		n++
		return true
	}
	var seen []bool
	return csrfix.Kernel{
		Prepare: func(context.Context, *csrfix.Graph, csrfix.Query) error { n = 0; return nil },
		Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
			err := search.DFSCtx(ctx, g.C, q.Src, visit)
			return perf.Result{Count: n}, err
		},
		Digest: func(_ *csrfix.Graph, q csrfix.Query, res perf.Result) uint64 { return countDigest(q, res.Count) },
		Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
			return csrfix.Expect(res, countDigest(q, reached(g.RefAdj().BFSDepths(q.Src))))
		},
		SerialCheck: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query, _ perf.Result) error {
			if len(seen) != g.N {
				seen = make([]bool, g.N)
			}
			clear(seen)
			if err := search.DFSCtx(ctx, g.C, q.Src, func(v graph.NodeID, _ int) bool {
				seen[v] = true
				return true
			}); err != nil {
				return err
			}
			d := g.RefAdj().BFSDepths(q.Src)
			ref := make([]bool, len(d))
			for i, x := range d {
				ref[i] = x >= 0
			}
			if got, want := reachDigest(q.Src, seen), reachDigest(q.Src, ref); got != want {
				return fmt.Errorf("reached-set digest %#x, reference %#x", got, want)
			}
			return nil
		},
	}, nil
}

// bellmanFordRef relaxes every arc n-1 times (stopping early at a pass
// without change): the textbook edge-list form, independent of the CSR.
func bellmanFordRef(g *csrfix.Graph, src graph.NodeID) []float64 {
	d := make([]float64, g.N)
	for i := range d {
		d[i] = math.Inf(1)
	}
	d[src] = 0
	for range g.N - 1 {
		changed := false
		for k := range g.Src {
			u, v := g.Src[k], g.Dst[k]
			if nd := d[u] + g.W[k]; !math.IsInf(d[u], 1) && nd < d[v] {
				d[v] = nd
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return d
}

// sssKernel is Dijkstra (DijkstraInto) or Bellman-Ford (BellmanFordInto).
func sssKernel(bellmanFord bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var dist []float64
		var parent []graph.NodeID
		var found []bool
		var out []float64
		return csrfix.Kernel{
			Prepare: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query) error {
				if len(dist) != g.N {
					dist, parent, found, out = make([]float64, g.N), make([]graph.NodeID, g.N), make([]bool, g.N), make([]float64, g.N)
				}
				return nil
			},
			Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
				if bellmanFord {
					return perf.Result{}, search.BellmanFordInto(ctx, g.C, q.Src, dist, parent, found)
				}
				return perf.Result{}, search.DijkstraInto(ctx, g.C, q.Src, dist, parent, found)
			},
			// The settled nodes are counted from found after the clock
			// stops: the scan is not the shortest-path work.
			Count: func(*csrfix.Graph, csrfix.Query, perf.Result) int64 {
				var n int64
				for _, f := range found {
					if f {
						n++
					}
				}
				return n
			},
			Digest: func(_ *csrfix.Graph, q csrfix.Query, _ perf.Result) uint64 {
				for i := range out {
					out[i] = math.Inf(1)
					if found[i] {
						out[i] = dist[i]
					}
				}
				return csrfix.DistDigest(q.Src, out)
			},
			Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
				var ref []float64
				if bellmanFord {
					ref = bellmanFordRef(g, q.Src)
				} else {
					ref = g.RefAdj().Dijkstra(q.Src)
				}
				if n := reachedDist(ref); res.Count != n {
					return fmt.Errorf("%d nodes settled, reference reaches %d", res.Count, n)
				}
				return csrfix.Expect(res, csrfix.DistDigest(q.Src, ref))
			},
		}, nil
	}
}

// reachedDist returns how many entries of a reference distance vector are
// finite.
func reachedDist(d []float64) int64 {
	var n int64
	for _, x := range d {
		if !math.IsInf(x, 1) {
			n++
		}
	}
	return n
}

// pairKernel is bidirectional Dijkstra (rmat fixture, cached reverse CSR) or
// A* (grid fixture, Manhattan distance: admissible because every weight is
// at least 1).
func pairKernel(astar bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var dist []float64
		var parent []graph.NodeID
		var found []bool
		var path []graph.NodeID
		var cost float64
		var reached bool
		// The A* heuristic is the query's input: Prepare aims it at the
		// query's target, so Run only calls the kernel.
		var side, dr, dc int
		h := func(v graph.NodeID) float64 {
			r, c := int(v)/side, int(v)%side //nolint:gosec // G115: ids < n
			return float64(abs(r-dr) + abs(c-dc))
		}
		return csrfix.Kernel{
			Views: csrfix.ViewRev.If(!astar),
			Prepare: func(_ context.Context, g *csrfix.Graph, q csrfix.Query) error {
				reached = true
				if !astar {
					return nil
				}
				if g.Side == 0 {
					return errors.New("paths: AStar needs a grid fixture")
				}
				if len(dist) != g.N {
					dist, parent, found = make([]float64, g.N), make([]graph.NodeID, g.N), make([]bool, g.N)
				}
				side, dr, dc = g.Side, int(q.Dst)/g.Side, int(q.Dst)%g.Side //nolint:gosec // G115: ids < n
				return nil
			},
			Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
				var err error
				if astar {
					cost, err = search.AStarInto(ctx, g.C, q.Src, q.Dst, h, dist, parent, found, &path)
				} else {
					path, cost, err = search.BidirectionalDijkstraOnCtx(ctx, g.C, g.Rev(), q.Src, q.Dst)
				}
				if err != nil && errors.Is(err, search.ErrNoPath) {
					reached, err = false, nil // unreachable: an answer, not a failure
				}
				return perf.Result{Count: 1}, err
			},
			Digest: func(_ *csrfix.Graph, q csrfix.Query, _ perf.Result) uint64 {
				if !reached {
					return pairDigest(q, math.MaxUint64)
				}
				return pairDigest(q, math.Float64bits(cost))
			},
			Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
				ref := g.RefAdj().Dijkstra(q.Src)[q.Dst]
				if !reached {
					path = nil
				}
				if math.IsInf(ref, 1) {
					if reached {
						return fmt.Errorf("found a path of cost %g, reference unreachable", cost)
					}
					return csrfix.Expect(res, pairDigest(q, math.MaxUint64))
				}
				if err := validPath(g.RefAdj(), path, q); err != nil {
					return err
				}
				if c := pathCost(g.RefAdj(), path); c != ref {
					return fmt.Errorf("returned path costs %g, reference distance %g", c, ref)
				}
				return csrfix.Expect(res, pairDigest(q, math.Float64bits(ref)))
			},
		}, nil
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func yenKernel(p perf.Params) (csrfix.Kernel, error) {
	k, err1 := p.Int("k")
	impl, err2 := p.Str("impl")
	if err := errors.Join(err1, err2); err != nil {
		return csrfix.Kernel{}, err
	}
	if k < 1 || (impl != "yen" && impl != "loopless") {
		return csrfix.Kernel{}, fmt.Errorf("paths: YenK needs k >= 1 and impl yen or loopless, got %d and %q", k, impl)
	}
	run := func(ctx context.Context, impl string, g *csrfix.Graph, q csrfix.Query) ([]search.YenPath[float64], error) {
		if impl == "yen" {
			return search.YenKShortestCtx(ctx, g.C, q.Src, q.Dst, int(k))
		}
		return search.KShortestPathsLooplessCtx(ctx, g.C, q.Src, q.Dst, int(k))
	}
	digest := func(q csrfix.Query, ps []search.YenPath[float64]) uint64 {
		h := pairDigest(q, uint64(len(ps)))
		for _, p := range ps {
			h = csrfix.Fold(h, math.Float64bits(p.Cost))
			for _, v := range p.Nodes {
				h = csrfix.Fold(h, uint64(v))
			}
		}
		return h
	}
	var out []search.YenPath[float64]
	return csrfix.Kernel{
		Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
			var err error
			out, err = run(ctx, impl, g, q)
			return perf.Result{Count: int64(len(out))}, err
		},
		Digest: func(_ *csrfix.Graph, q csrfix.Query, _ perf.Result) uint64 { return digest(q, out) },
		Check: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
			if err := csrfix.Expect(res, digest(q, out)); err != nil {
				return err
			}
			a := g.RefAdj()
			ref := a.Dijkstra(q.Src)[q.Dst]
			if math.IsInf(ref, 1) != (len(out) == 0) {
				return fmt.Errorf("%d paths, reference distance %g", len(out), ref)
			}
			seen := make(map[string]bool)
			for i, p := range out {
				if err := validPath(a, p.Nodes, q); err != nil {
					return err
				}
				if c := pathCost(a, p.Nodes); c != p.Cost {
					return fmt.Errorf("path %d reports cost %g, its arcs cost %g", i, p.Cost, c)
				}
				if i == 0 && p.Cost != ref {
					return fmt.Errorf("first path costs %g, reference distance %g", p.Cost, ref)
				}
				if i > 0 && p.Cost < out[i-1].Cost {
					return fmt.Errorf("path %d costs %g, less than path %d", i, p.Cost, i-1)
				}
				key := fmt.Sprint(p.Nodes)
				if seen[key] {
					return fmt.Errorf("path %d repeats %v", i, p.Nodes)
				}
				seen[key] = true
				if len(slices.Compact(slices.Sorted(slices.Values(p.Nodes)))) != len(p.Nodes) {
					return fmt.Errorf("path %d is not loopless: %v", i, p.Nodes)
				}
			}
			// Cross-check: on a simple graph both enumerators return the same
			// cost sequence (ties may order equal-cost paths differently).
			other := map[string]string{"yen": "loopless", "loopless": "yen"}[impl]
			alt, err := run(ctx, other, g, q)
			if err != nil {
				return err
			}
			if len(alt) != len(out) {
				return fmt.Errorf("%s returned %d paths, %s %d", impl, len(out), other, len(alt))
			}
			for i := range alt {
				if alt[i].Cost != out[i].Cost {
					return fmt.Errorf("path %d costs %g under %s, %g under %s", i, out[i].Cost, impl, alt[i].Cost, other)
				}
			}
			return nil
		},
	}, nil
}

// floydRef returns the dense all-pairs distance matrix (+Inf: unreachable;
// the diagonal is 0), the textbook triple loop over the cheapest parallel arc.
func floydRef(g *csrfix.Graph) []float64 {
	n := g.N
	d := make([]float64, n*n)
	for i := range d {
		d[i] = math.Inf(1)
	}
	for i := range n {
		d[i*n+i] = 0
	}
	for k := range g.Src {
		i := int(g.Src[k])*n + int(g.Dst[k]) //nolint:gosec // G115: ids < n
		d[i] = min(d[i], g.W[k])
	}
	for k := range n {
		for i := range n {
			dik := d[i*n+k]
			if math.IsInf(dik, 1) {
				continue
			}
			for j := range n {
				if v := dik + d[k*n+j]; v < d[i*n+j] {
					d[i*n+j] = v
				}
			}
		}
	}
	return d
}

func matrixDigest(n int, at func(i, j int) (float64, bool)) uint64 {
	var h uint64
	for i := range n {
		for j := range n {
			d, ok := at(i, j)
			if !ok {
				h = csrfix.Fold(h, 0)
				continue
			}
			h = csrfix.Fold(csrfix.Fold(h, 1), math.Float64bits(d+0))
		}
	}
	return h
}

func apspKernel(p perf.Params) (csrfix.Kernel, error) {
	impl, err1 := p.Str("impl")
	workers, err2 := p.Int("workers")
	if err := errors.Join(err1, err2); err != nil {
		return csrfix.Kernel{}, err
	}
	if !slices.Contains([]string{"dijkstra", "floyd", "floyd-par", "johnson", "johnson-par"}, impl) || workers < 1 {
		return csrfix.Kernel{}, fmt.Errorf("paths: APSP impl %q unknown or workers %d < 1", impl, workers)
	}
	var a *search.APSP[float64]
	return csrfix.Kernel{
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			switch impl {
			case "dijkstra":
				a, err = search.DijkstraAPSPCtx(ctx, g.C)
			case "floyd":
				a, err = search.FloydWarshallCtx(ctx, g.C)
			case "floyd-par":
				a, err = search.FloydWarshallParallelCtx(ctx, g.C, int(workers))
			case "johnson":
				a, err = search.JohnsonAPSPCtx(ctx, g.C)
			default:
				a, err = search.JohnsonAPSPParallelCtx(ctx, g.C, int(workers))
			}
			if err != nil {
				return perf.Result{}, err
			}
			return perf.Result{Count: int64(g.N) * int64(g.N)}, nil
		},
		Digest: func(g *csrfix.Graph, _ csrfix.Query, _ perf.Result) uint64 {
			return matrixDigest(g.N, func(i, j int) (float64, bool) {
				return a.At(graph.NodeID(i), graph.NodeID(j)) //nolint:gosec // G115: ids < n
			})
		},
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, res perf.Result) error {
			if g.N > csrfix.CubicLimit {
				return nil // reference too costly; the fixture is beyond CubicLimit
			}
			ref, err := csrfix.MemoOf(g, "paths/apsp-digest", func() (uint64, error) {
				d := floydRef(g)
				return matrixDigest(g.N, func(i, j int) (float64, bool) {
					v := d[i*g.N+j]
					return v, !math.IsInf(v, 1)
				}), nil
			})
			if err != nil {
				return err
			}
			return csrfix.Expect(res, ref)
		},
	}, nil
}

func diameterKernel(perf.Params) (csrfix.Kernel, error) {
	var lo, hi int
	var exact bool
	return csrfix.Kernel{
		Views: csrfix.ViewSym,
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			lo, hi, exact, err = search.DiameterCtx(ctx, g.Sym())
			return perf.Result{Count: int64(len(g.Live))}, err
		},
		Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 {
			return csrfix.Fold(csrfix.Fold(0, uint64(lo)), uint64(hi)) //nolint:gosec // G115: lo, hi >= 0
		},
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, res perf.Result) error {
			if !exact {
				return fmt.Errorf("paths: Diameter returned an inexact [%d, %d]", lo, hi)
			}
			if g.N > csrfix.QuadraticLimit || len(g.Live) == 0 {
				return nil
			}
			ref, err := csrfix.MemoOf(g, "paths/diameter", func() (int, error) {
				a := g.RefSym()
				comp := a.BFSDepths(g.Live[0])
				best := 0
				for u, d := range comp {
					if d < 0 {
						continue
					}
					for _, x := range a.BFSDepths(graph.NodeID(u)) {
						best = max(best, int(x))
					}
				}
				return best, nil
			})
			if err != nil {
				return err
			}
			return csrfix.Expect(res, csrfix.Fold(csrfix.Fold(0, uint64(ref)), uint64(ref))) //nolint:gosec // G115: ref >= 0
		},
	}, nil
}
