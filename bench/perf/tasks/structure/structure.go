// Package structure is the benchmark task family of GoGraph's structural
// algorithms (package search): weakly and strongly connected components,
// k-cores, triangle counting, Prim's MST, topological sort, Eulerian circuits,
// biconnected components and the Hungarian assignment. Scripts live under
// bench/perf/scripts/structure.
//
// Responsibility: measure each algorithm over a deterministic fixture and
// verify every result in Teardown (Lucene §11 #19) against an independent
// reference or a validity certificate: the component partition against
// union-find, triangles against a naive count, the MST weight against
// Kruskal, the order and circuit validity, articulation points and bridges by
// vertex and edge removal, and the assignment against brute force. Traversal
// and shortest paths belong to the paths family. WCCStore (store.go) runs the
// components over the paged store instead of a CSR in memory: its Do is the
// projection of the store and the algorithm, where WCC is the algorithm alone.
//
// Concurrency: task instances are per worker (perf.Task); fixtures are
// immutable and shared (csrfix.Graph); the store StructureStore opens is only
// read after it.
package structure

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/ds"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

var pkgs = []string{"search", "graph/csr"}

var workersParam = perf.ParamSpec{Name: "workers", Kind: perf.KindInt, Default: "4", Doc: "worker goroutines of the parallel form"}

// Register declares the structure property structure.iters and task types: StructureGraph, StructureSources, WCC,
// WCCParallel, StructureStore, WCCStore, TarjanSCC, KCore, CountTriangles, CountTrianglesParallel,
// PrimMST, TopologicalSort, Hierholzer, HierholzerUndirected, BCC and
// Hungarian.
func Register(reg *perf.Registry) error {
	f := csrfix.NewFamily("structure", "Structure")
	return errors.Join(
		f.Register(reg, csrfix.GenRMAT),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "WCC", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, New: wccKernel(false)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "WCCParallel", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, New: wccKernel(true),
			Params: []perf.ParamSpec{workersParam}}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "TarjanSCC", Unit: "node", Packages: pkgs, Graph: csrfix.GenRMAT, New: sccKernel}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "KCore", Unit: "node", Packages: pkgs, Graph: csrfix.GenSimple, New: kcoreKernel}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "CountTriangles", Unit: "triangle", Packages: pkgs, Graph: csrfix.GenSimple, New: triKernel(false)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "CountTrianglesParallel", Unit: "triangle", Packages: pkgs, Graph: csrfix.GenSimple, New: triKernel(true),
			Params: []perf.ParamSpec{workersParam}}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "PrimMST", Unit: "node", Packages: pkgs, Graph: csrfix.GenSimple, Sources: true, New: primKernel}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "TopologicalSort", Unit: "node", Packages: pkgs, Graph: csrfix.GenDAG, New: topoKernel}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "Hierholzer", Unit: "arc", Packages: pkgs, Graph: csrfix.GenEuler, New: eulerKernel(false)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "HierholzerUndirected", Unit: "edge", Packages: pkgs, Graph: csrfix.GenEuler, New: eulerKernel(true)}),
		f.RegisterAlgo(reg, &csrfix.Algo{Name: "BCC", Unit: "node", Packages: pkgs, Graph: csrfix.GenSimple, New: bccKernel}),
		reg.Register(hungarianTask()),
		registerStore(reg, f),
	)
}

// countReps returns the number of distinct representatives among marked nodes.
func countReps(rep []int, mark []bool) int {
	seen := make(map[int]bool)
	for v, r := range rep {
		if mark[v] {
			seen[r] = true
		}
	}
	return len(seen)
}

// wccRef is the digest of the components of g by union-find (ds) over every arc.
func wccRef(g *csrfix.Graph) (uint64, error) {
	return csrfix.MemoOf(g, "structure/wcc", func() (uint64, error) {
		u := ds.NewSlice(g.N)
		for k := range g.Src {
			u.Union(int(g.Src[k]), int(g.Dst[k])) //nolint:gosec // G115: ids < n
		}
		rep := make([]int, g.N)
		for v := range rep {
			rep[v] = u.Find(v)
		}
		live := g.LiveMask()
		can := csrfix.Canonical(rep, live)
		return csrfix.Fold(csrfix.PartitionDigest(can, live), uint64(countReps(can, live))), nil //nolint:gosec // G115: count >= 0
	})
}

func wccKernel(parallel bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(p perf.Params) (csrfix.Kernel, error) {
		workers := int64(1)
		if parallel {
			var err error
			if workers, err = p.Int("workers"); err != nil {
				return csrfix.Kernel{}, err
			}
			if workers < 1 {
				return csrfix.Kernel{}, errors.New("structure: WCCParallel needs workers >= 1")
			}
		}
		var comp []int
		var k int
		return csrfix.Kernel{
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				if parallel {
					comp, k, err = search.WCCParallelCtx(ctx, g.C, int(workers))
				} else {
					comp, k, err = search.WCCCtx(ctx, g.C)
				}
				if err != nil {
					return perf.Result{}, err
				}
				return perf.Result{Count: int64(len(g.Live))}, nil
			},
			Digest: func(g *csrfix.Graph, _ csrfix.Query, _ perf.Result) uint64 {
				live := g.LiveMask()
				return csrfix.Fold(csrfix.PartitionDigest(csrfix.Canonical(comp, live), live), uint64(k)) //nolint:gosec // G115: k >= 0
			},
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, res perf.Result) error {
				ref, err := wccRef(g)
				if err != nil {
					return err
				}
				return csrfix.Expect(res, ref)
			},
		}, nil
	}
}

// kosaraju returns one label per node (its SCC's first-finished root), by
// Kosaraju's two passes over the reference adjacency and its reverse.
func kosaraju(a *csrfix.Adj) []int {
	n := a.N
	order := make([]int, 0, n)
	seen := make([]bool, n)
	type frame struct{ v, k int }
	for s := range n {
		if seen[s] {
			continue
		}
		seen[s] = true
		stack := []frame{{s, a.Off[s]}}
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.k < a.Off[top.v+1] {
				w := a.To[top.k]
				top.k++
				if !seen[w] {
					seen[w] = true
					stack = append(stack, frame{w, a.Off[w]})
				}
				continue
			}
			order = append(order, top.v)
			stack = stack[:len(stack)-1]
		}
	}
	r := a.Reverse()
	label := make([]int, n)
	for i := range label {
		label[i] = -1
	}
	for i := n - 1; i >= 0; i-- {
		s := order[i]
		if label[s] >= 0 {
			continue
		}
		label[s] = s
		q := []int{s}
		for h := 0; h < len(q); h++ {
			u := q[h]
			for k := r.Off[u]; k < r.Off[u+1]; k++ {
				if w := r.To[k]; label[w] < 0 {
					label[w] = s
					q = append(q, w)
				}
			}
		}
	}
	return label
}

func sccKernel(perf.Params) (csrfix.Kernel, error) {
	var comps [][]graph.NodeID
	return csrfix.Kernel{
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			if comps, err = search.TarjanSCCCtx(ctx, g.C); err != nil {
				return perf.Result{}, err
			}
			return perf.Result{Count: int64(len(g.Live))}, nil
		},
		Digest: func(g *csrfix.Graph, _ csrfix.Query, _ perf.Result) uint64 {
			label := make([]int, g.N)
			for i := range label {
				label[i] = -1
			}
			for i, c := range comps {
				for _, v := range c {
					label[v] = i
				}
			}
			live := g.LiveMask()
			can := csrfix.Canonical(label, live)
			return csrfix.Fold(csrfix.PartitionDigest(can, live), uint64(len(comps)))
		},
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, res perf.Result) error {
			ref, err := csrfix.MemoOf(g, "structure/scc", func() (uint64, error) {
				live := g.LiveMask()
				can := csrfix.Canonical(kosaraju(g.RefAdj()), live)
				return csrfix.Fold(csrfix.PartitionDigest(can, live), uint64(countReps(can, live))), nil //nolint:gosec // G115: count >= 0
			})
			if err != nil {
				return err
			}
			return csrfix.Expect(res, ref)
		},
	}, nil
}

// coreRef is the naive peeling: repeatedly remove a vertex of minimum
// remaining degree; its coreness is the largest minimum seen so far.
func coreRef(a *csrfix.Adj) []int {
	deg := make([]int, a.N)
	for v := range a.N {
		deg[v] = a.Off[v+1] - a.Off[v]
	}
	gone := make([]bool, a.N)
	core := make([]int, a.N)
	k := 0
	for range a.N {
		best := -1
		for v := range a.N {
			if !gone[v] && (best < 0 || deg[v] < deg[best]) {
				best = v
			}
		}
		k = max(k, deg[best])
		core[best] = k
		gone[best] = true
		for e := a.Off[best]; e < a.Off[best+1]; e++ {
			if w := a.To[e]; !gone[w] {
				deg[w]--
			}
		}
	}
	return core
}

func intsDigest(xs []int) uint64 {
	var h uint64
	for _, x := range xs {
		h = csrfix.Fold(h, uint64(int64(x))) //nolint:gosec // G115: bit pattern
	}
	return h
}

func kcoreKernel(perf.Params) (csrfix.Kernel, error) {
	var core []int
	return csrfix.Kernel{
		Views: csrfix.ViewSym,
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			core, err = search.KCoreCtx(ctx, g.Sym())
			return perf.Result{Count: int64(len(g.Live))}, err
		},
		Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return intsDigest(core) },
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, res perf.Result) error {
			if g.N > csrfix.QuadraticLimit {
				return nil
			}
			ref, err := csrfix.MemoOf(g, "structure/kcore", func() (uint64, error) { return intsDigest(coreRef(g.RefSym())), nil })
			if err != nil {
				return err
			}
			return csrfix.Expect(res, ref)
		},
	}, nil
}

func triDigest(total int64, per []int64) uint64 {
	h := csrfix.Fold(0, uint64(total)) //nolint:gosec // G115: total >= 0
	for _, x := range per {
		h = csrfix.Fold(h, uint64(x)) //nolint:gosec // G115: counts >= 0
	}
	return h
}

// triRef counts every triangle u < v < w once by intersecting neighbour sets
// of the simple undirected reference adjacency.
func triRef(a *csrfix.Adj) (int64, []int64) {
	nb := make([]map[int]bool, a.N)
	for u := range a.N {
		nb[u] = make(map[int]bool)
		for k := a.Off[u]; k < a.Off[u+1]; k++ {
			nb[u][a.To[k]] = true
		}
	}
	per := make([]int64, a.N)
	var total int64
	for u := range a.N {
		for v := range nb[u] {
			if v <= u {
				continue
			}
			for w := range nb[v] {
				if w > v && nb[u][w] {
					total++
					per[u]++
					per[v]++
					per[w]++
				}
			}
		}
	}
	return total, per
}

func triKernel(parallel bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(p perf.Params) (csrfix.Kernel, error) {
		workers := int64(1)
		if parallel {
			var err error
			if workers, err = p.Int("workers"); err != nil {
				return csrfix.Kernel{}, err
			}
			if workers < 1 {
				return csrfix.Kernel{}, errors.New("structure: CountTrianglesParallel needs workers >= 1")
			}
		}
		var total int64
		var per []int64
		return csrfix.Kernel{
			Views: csrfix.ViewSym,
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				if parallel {
					total, per, err = search.CountTrianglesParallelCtx(ctx, g.Sym(), int(workers))
				} else {
					total, per, err = search.CountTrianglesCtx(ctx, g.Sym())
				}
				return perf.Result{Count: total}, err
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return triDigest(total, per) },
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, res perf.Result) error {
				if g.N > csrfix.QuadraticLimit {
					return nil
				}
				ref, err := csrfix.MemoOf(g, "structure/triangles", func() (uint64, error) {
					return triDigest(triRef(g.RefSym())), nil
				})
				if err != nil {
					return err
				}
				return csrfix.Expect(res, ref)
			},
		}, nil
	}
}

// kruskalRef returns the minimum spanning forest weight of src's component:
// Kruskal over the simple fixture's undirected edges, with its own union-find.
func kruskalRef(g *csrfix.Graph, src graph.NodeID) float64 {
	comp := g.RefSym().BFSDepths(src)
	idx := make([]int, 0, len(g.Src))
	for k := range g.Src {
		if comp[g.Src[k]] >= 0 {
			idx = append(idx, k)
		}
	}
	slices.SortFunc(idx, func(a, b int) int { return cmp.Compare(g.W[a], g.W[b]) })
	parent := make([]int, g.N)
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	var total float64
	for _, k := range idx {
		a, b := find(int(g.Src[k])), find(int(g.Dst[k])) //nolint:gosec // G115: ids < n
		if a != b {
			parent[a] = b
			total += g.W[k]
		}
	}
	return total
}

func primKernel(perf.Params) (csrfix.Kernel, error) {
	digest := func(q csrfix.Query, n int64, w float64) uint64 {
		return csrfix.Fold(csrfix.Fold(csrfix.Fold(0, uint64(q.Src)), uint64(n)), math.Float64bits(w)) //nolint:gosec // G115: n >= 0
	}
	var found []bool
	var total float64
	return csrfix.Kernel{
		Views: csrfix.ViewSym,
		Run: func(ctx context.Context, g *csrfix.Graph, q csrfix.Query) (perf.Result, error) {
			var err error
			_, found, total, err = search.PrimMSTCtx(ctx, g.Sym(), q.Src)
			return perf.Result{}, err
		},
		// The spanned nodes are counted from found after the clock stops:
		// the scan is not the spanning-tree work.
		Count: func(*csrfix.Graph, csrfix.Query, perf.Result) int64 {
			var n int64
			for _, f := range found {
				if f {
					n++
				}
			}
			return n
		},
		Digest: func(_ *csrfix.Graph, q csrfix.Query, res perf.Result) uint64 { return digest(q, res.Count, total) },
		Check: func(_ context.Context, g *csrfix.Graph, q csrfix.Query, res perf.Result) error {
			var n int64
			for _, d := range g.RefSym().BFSDepths(q.Src) {
				if d >= 0 {
					n++
				}
			}
			return csrfix.Expect(res, digest(q, n, kruskalRef(g, q.Src)))
		},
	}, nil
}

func nodesDigest(xs []graph.NodeID) uint64 {
	var h uint64
	for _, x := range xs {
		h = csrfix.Fold(h, uint64(x))
	}
	return h
}

func topoKernel(perf.Params) (csrfix.Kernel, error) {
	var order []graph.NodeID
	return csrfix.Kernel{
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			order, err = search.TopologicalSortCtx(ctx, g.C)
			return perf.Result{Count: int64(len(order))}, err
		},
		Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return nodesDigest(order) },
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
			// Certificate: a permutation of the live nodes with every arc forward.
			pos := make([]int, g.N)
			for i := range pos {
				pos[i] = -1
			}
			for i, v := range order {
				if pos[v] >= 0 {
					return fmt.Errorf("node %d appears twice", v)
				}
				pos[v] = i
			}
			if len(order) != len(g.Live) {
				return fmt.Errorf("order holds %d nodes, %d are live", len(order), len(g.Live))
			}
			for k := range g.Src {
				if pos[g.Src[k]] < 0 || pos[g.Src[k]] >= pos[g.Dst[k]] {
					return fmt.Errorf("arc %d→%d is not forward in the order", g.Src[k], g.Dst[k])
				}
			}
			return nil
		},
	}, nil
}

func eulerKernel(undirected bool) func(perf.Params) (csrfix.Kernel, error) {
	return func(perf.Params) (csrfix.Kernel, error) {
		var trail []graph.NodeID
		return csrfix.Kernel{
			Views: csrfix.ViewSym.If(undirected),
			Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
				var err error
				if undirected {
					trail, err = search.HierholzerUndirectedCtx(ctx, g.Sym())
				} else {
					trail, err = search.HierholzerCtx(ctx, g.C)
				}
				return perf.Result{Count: int64(max(len(trail)-1, 0))}, err
			},
			Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return nodesDigest(trail) },
			Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
				// Certificate: a closed trail that uses every relationship once.
				if len(trail) != len(g.Src)+1 || trail[0] != trail[len(trail)-1] {
					return fmt.Errorf("trail of %d nodes over %d relationships is not a closed circuit", len(trail), len(g.Src))
				}
				left := make(map[[2]graph.NodeID]int)
				key := func(u, v graph.NodeID) [2]graph.NodeID {
					if undirected && u > v {
						u, v = v, u
					}
					return [2]graph.NodeID{u, v}
				}
				for k := range g.Src {
					left[key(g.Src[k], g.Dst[k])]++
				}
				for i := 1; i < len(trail); i++ {
					kk := key(trail[i-1], trail[i])
					if left[kk] == 0 {
						return fmt.Errorf("step %d→%d uses no unused relationship", trail[i-1], trail[i])
					}
					left[kk]--
				}
				return nil
			},
		}, nil
	}
}

func bccDigest(r search.BCCResult) uint64 {
	art := slices.Clone(r.Articulation)
	slices.Sort(art)
	h := csrfix.Fold(nodesDigest(art), uint64(len(r.Components)))
	br := make([][2]graph.NodeID, len(r.Bridges))
	for i, b := range r.Bridges {
		br[i] = [2]graph.NodeID{min(b[0], b[1]), max(b[0], b[1])}
	}
	slices.SortFunc(br, func(a, b [2]graph.NodeID) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	for _, b := range br {
		h = csrfix.Fold(csrfix.Fold(h, uint64(b[0])), uint64(b[1]))
	}
	sizes := make([]int, len(r.Components))
	for i, c := range r.Components {
		sizes[i] = len(c)
	}
	slices.Sort(sizes)
	return csrfix.Fold(h, intsDigest(sizes))
}

// cutRef returns the articulation points and bridges of the simple
// undirected fixture by removal: a vertex (edge) is one when removing it
// raises the number of components.
func cutRef(g *csrfix.Graph) (art []graph.NodeID, bridges [][2]graph.NodeID) {
	a := g.RefSym()
	live := g.LiveMask()
	count := func(skipV, skipA, skipB int) int {
		seen := make([]bool, a.N)
		k := 0
		for s := range a.N {
			if seen[s] || !live[s] || s == skipV {
				continue
			}
			k++
			seen[s] = true
			q := []int{s}
			for h := 0; h < len(q); h++ {
				u := q[h]
				for e := a.Off[u]; e < a.Off[u+1]; e++ {
					w := a.To[e]
					if w == skipV || seen[w] || (u == skipA && w == skipB) || (u == skipB && w == skipA) {
						continue
					}
					seen[w] = true
					q = append(q, w)
				}
			}
		}
		return k
	}
	base := count(-1, -1, -1)
	for _, v := range g.Live {
		if deg := a.Off[v+1] - a.Off[v]; deg > 1 && count(int(v), -1, -1) > base { //nolint:gosec // G115: ids < n
			art = append(art, v)
		}
	}
	for k := range g.Src {
		if count(-1, int(g.Src[k]), int(g.Dst[k])) > base { //nolint:gosec // G115: ids < n
			bridges = append(bridges, [2]graph.NodeID{g.Src[k], g.Dst[k]})
		}
	}
	return art, bridges
}

func bccKernel(perf.Params) (csrfix.Kernel, error) {
	var out search.BCCResult
	return csrfix.Kernel{
		Views: csrfix.ViewSym,
		Run: func(ctx context.Context, g *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
			var err error
			out, err = search.HopcroftTarjanBCCCtx(ctx, g.Sym())
			return perf.Result{Count: int64(len(g.Live))}, err
		},
		Digest: func(*csrfix.Graph, csrfix.Query, perf.Result) uint64 { return bccDigest(out) },
		Check: func(_ context.Context, g *csrfix.Graph, _ csrfix.Query, _ perf.Result) error {
			if g.N > csrfix.CubicLimit {
				return nil
			}
			type cuts struct {
				art     []graph.NodeID
				bridges [][2]graph.NodeID
			}
			ref, err := csrfix.MemoOf(g, "structure/cuts", func() (cuts, error) {
				a, b := cutRef(g)
				return cuts{a, b}, nil
			})
			if err != nil {
				return err
			}
			art := slices.Clone(out.Articulation)
			slices.Sort(art)
			if !slices.Equal(art, ref.art) {
				return fmt.Errorf("%d articulation points, reference %d", len(art), len(ref.art))
			}
			got := make(map[[2]graph.NodeID]bool)
			for _, b := range out.Bridges {
				got[[2]graph.NodeID{min(b[0], b[1]), max(b[0], b[1])}] = true
			}
			if len(got) != len(ref.bridges) {
				return fmt.Errorf("%d bridges, reference %d", len(got), len(ref.bridges))
			}
			for _, b := range ref.bridges {
				if !got[b] {
					return fmt.Errorf("bridge %d–%d missing", b[0], b[1])
				}
			}
			// Every non-isolated node lies in a component of at least 2 nodes,
			// and every bridge is a 2-node component.
			in := make([]bool, g.N)
			two := make(map[[2]graph.NodeID]bool)
			for _, c := range out.Components {
				if len(c) < 2 {
					return fmt.Errorf("biconnected component of %d node", len(c))
				}
				for _, v := range c {
					in[v] = true
				}
				if len(c) == 2 {
					two[[2]graph.NodeID{min(c[0], c[1]), max(c[0], c[1])}] = true
				}
			}
			for _, v := range g.Live {
				if !in[v] {
					return fmt.Errorf("live node %d is in no biconnected component", v)
				}
			}
			for b := range got {
				if !two[b] {
					return fmt.Errorf("bridge %d–%d is not a 2-node component", b[0], b[1])
				}
			}
			return nil
		},
	}, nil
}

// hungarianSize maps the scale to the assignment size: 8 (brute-force
// verified), 128 or 512.
func hungarianSize(scale string) (int, error) {
	switch scale {
	case csrfix.ScaleTiny:
		return 8, nil
	case csrfix.ScaleSmall:
		return 128, nil
	case csrfix.ScaleLarge:
		return 512, nil
	}
	return 0, fmt.Errorf("structure: scale %q is not tiny, small or large", scale)
}

// bruteAssign returns the minimum cost of a perfect assignment of the n×n
// matrix by enumerating every permutation (Heap's algorithm).
func bruteAssign(cost []float64, n int) float64 {
	perm := make([]int, n)
	for i := range perm {
		perm[i] = i
	}
	eval := func() float64 {
		var s float64
		for r, c := range perm {
			s += cost[r*n+c]
		}
		return s
	}
	best := eval()
	c := make([]int, n)
	for i := 0; i < n; {
		if c[i] < i {
			if i%2 == 0 {
				perm[0], perm[i] = perm[i], perm[0]
			} else {
				perm[c[i]], perm[i] = perm[i], perm[c[i]]
			}
			best = min(best, eval())
			c[i]++
			i = 0
			continue
		}
		c[i] = 0
		i++
	}
	return best
}

func hungarianTask() *perf.TaskType {
	return &perf.TaskType{
		Name: "Hungarian", Unit: "row", Packages: []string{"search"},
		New: func(perf.Params) (perf.Task, error) {
			var n int
			var cost, work []float64
			var out search.Assignment
			ok := false
			return &csrfix.Task{
				SetupFn: func(_ context.Context, rc *perf.RunContext) error {
					ok = false
					if cost == nil {
						scale, err := rc.PropStr(perf.PropScale)
						if err != nil {
							return err
						}
						if n, err = hungarianSize(scale); err != nil {
							return err
						}
						seed, err := rc.Seed()
						if err != nil {
							return err
						}
						cost = make([]float64, n*n)
						for i := range cost {
							cost[i] = float64(1 + csrfix.Mix(seed^0x68756e67^uint64(i))%1000)
						}
						work = make([]float64, n*n)
					}
					copy(work, cost) // the measured call gets a fresh matrix
					return nil
				},
				DoFn: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var err error
					out, err = search.HungarianCtx(ctx, work, n, n)
					return perf.Result{Count: int64(n)}, err
				},
				// The engine calls VerifyFn only after Do succeeded (the
				// task type declares no expected error), so the output is
				// marked valid for Teardown here, not in Do.
				VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					ok = true
					return csrfix.Fold(csrfix.Fold(0, math.Float64bits(out.TotalCost)), intsDigest(out.RowToCol)), nil
				},
				TeardownFn: func(context.Context, *perf.RunContext, perf.Result) error {
					if !ok {
						return nil
					}
					// Certificate: a permutation whose cost is the reported total.
					used := make([]bool, n)
					var s float64
					for r, c := range out.RowToCol {
						if c < 0 || c >= n || used[c] {
							return fmt.Errorf("%w: Hungarian: row %d assigned to column %d twice or out of range", csrfix.ErrMismatch, r, c)
						}
						used[c] = true
						s += cost[r*n+c]
					}
					if len(out.RowToCol) != n || s != out.TotalCost {
						return fmt.Errorf("%w: Hungarian: %d rows costing %g, reported %g", csrfix.ErrMismatch, len(out.RowToCol), s, out.TotalCost)
					}
					if n <= 9 {
						if ref := bruteAssign(cost, n); ref != out.TotalCost {
							return fmt.Errorf("%w: Hungarian: cost %g, brute force %g", csrfix.ErrMismatch, out.TotalCost, ref)
						}
					}
					return nil
				},
			}, nil
		},
	}
}
