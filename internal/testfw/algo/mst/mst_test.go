package mst_test

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// tree is the result of Prim's algorithm, forest that of Kruskal's.
type tree[W oracle.Weight] struct {
	Parent []graph.NodeID
	Found  []bool
	Total  W
}

type forest[W oracle.Weight] struct {
	Edges []search.MSTEdge[W]
	Total W
}

func prim[W oracle.Weight](ctx context.Context, c *csr.CSR[W], root graph.NodeID) (tree[W], error) {
	p, f, w, err := search.PrimMSTCtx(ctx, c, root)
	return tree[W]{p, f, w}, err
}

func kruskal[W oracle.Weight](ctx context.Context, c *csr.CSR[W]) (forest[W], error) {
	e, w, err := search.KruskalMSTCtx(ctx, c)
	return forest[W]{e, w}, err
}

func mustPrim[W oracle.Weight](t *testing.T, g *oracle.Graph[W], root graph.NodeID) tree[W] {
	t.Helper()
	p, err := prim(context.Background(), g.CSR(t).BuildSymmetric(), root)
	if err != nil {
		t.Fatalf("PrimMST from %d: %v\n%s", root, err, g)
	}
	return p
}

func mustKruskal[W oracle.Weight](t *testing.T, g *oracle.Graph[W]) forest[W] {
	t.Helper()
	k, err := kruskal(context.Background(), g.CSR(t).BuildSymmetric())
	if err != nil {
		t.Fatalf("KruskalMST: %v\n%s", err, g)
	}
	return k
}

func (f forest[W]) arcs() []oracle.Arc[W] {
	out := make([]oracle.Arc[W], len(f.Edges))
	for i, e := range f.Edges {
		out[i] = oracle.Arc[W]{From: e.From, To: e.To, W: e.Weight}
	}
	return out
}

// pairs returns the edges as (smaller, larger) ids in ascending order.
func (f forest[W]) pairs() [][2]graph.NodeID {
	out := make([][2]graph.NodeID, 0, len(f.Edges))
	for _, e := range f.Edges {
		out = append(out, [2]graph.NodeID{min(e.From, e.To), max(e.From, e.To)})
	}
	return sorted(out)
}

func (p tree[W]) pairs() [][2]graph.NodeID {
	var out [][2]graph.NodeID
	for v, u := range p.Parent {
		if p.Found[v] && u != graph.NodeID(v) {
			out = append(out, [2]graph.NodeID{min(u, graph.NodeID(v)), max(u, graph.NodeID(v))})
		}
	}
	return sorted(out)
}

func sorted(p [][2]graph.NodeID) [][2]graph.NodeID {
	slices.SortFunc(p, func(a, b [2]graph.NodeID) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	return p
}

// roots returns ids worth rooting Prim's algorithm at: every id of a small
// graph, else the suggested endpoints, the last id and the first live ones.
func roots[W oracle.Weight](g *oracle.Graph[W]) []graph.NodeID {
	var out []graph.NodeID
	live := g.Live()
	for v := range g.N {
		id := graph.NodeID(v)
		if g.N <= 16 || id == g.Source || id == g.Target || v == g.N-1 || (live[v] && len(out) < 6) {
			out = append(out, id)
		}
	}
	return out
}

// verify judges both algorithms on g against want and the certificates, and
// returns the number of trees judged.
func verify[W oracle.Weight](t *testing.T, g *oracle.Graph[W], want oracle.Forest[W]) (trees int) {
	t.Helper()
	k := mustKruskal(t, g)
	if k.Total != want.Total || len(k.Edges) != want.Edges {
		t.Fatalf("KruskalMST: %d edges of total %v, want %d of %v\n%s", len(k.Edges), k.Total, want.Edges, want.Total, g)
	}
	if err := oracle.CheckForest(g, k.arcs(), k.Total); err != nil {
		t.Fatalf("KruskalMST: %v\n%s", err, g)
	}
	for _, e := range k.Edges {
		if e.From > e.To {
			t.Fatalf("KruskalMST: edge %d–%d is not canonical (u ≤ v)\n%s", e.From, e.To, g)
		}
	}
	for _, root := range roots(g) {
		p := mustPrim(t, g, root)
		if p.Total != want.TreeTotal[root] {
			t.Fatalf("PrimMST from %d weighs %v, want %v\n%s", root, p.Total, want.TreeTotal[root], g)
		}
		if err := oracle.CheckTree(g, root, p.Parent, p.Found, p.Total); err != nil {
			t.Fatalf("PrimMST from %d: %v\n%s", root, err, g)
		}
		trees++
	}
	return trees
}

// domains are the inputs whose sums are exact: overflowing and non-finite
// weights have no defined total.
func domains[W oracle.Weight](except ...oracle.Domain) []oracle.Domain {
	return oracle.Domains[W](append(except, oracle.DomainOvf, oracle.DomainNonFinite)...)
}

func sweep[W oracle.Weight](t *testing.T) {
	for _, d := range domains[W]() {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			graphs, trees := testfw.AtLeast(r, 5), 0
			for range graphs {
				g := oracle.Generate[W](r, d, oracle.Spec{N: 3 + r.IntN(14)})
				trees += verify(t, g, oracle.MinimumForest(g))
			}
			t.Logf("compared %d forests and %d trees", graphs, trees)
			if trees == 0 && d != oracle.DomainEmpty {
				t.Error("no tree was compared")
			}
		})
	}
}

// TestMSTOracle compares both algorithms with the reference and certifies every
// answer, on every domain and on weight types of every kind and width class.
func TestMSTOracle(t *testing.T) {
	testfw.Begin(t)
	t.Run("float64", sweep[float64])
	t.Run("float32", sweep[float32])
	t.Run("int64", sweep[int64])
	t.Run("int8", sweep[int8])
	t.Run("uint16", sweep[uint16])
}

// TestMSTBruteForce compares both algorithms with the exhaustive minimum over
// every spanning forest.
func TestMSTBruteForce(t *testing.T) {
	testfw.Begin(t)
	for _, d := range domains[int64]() {
		t.Run(string(d), func(t *testing.T) {
			r := testfw.Begin(t).Rand()
			done := 0
			for range 40 {
				g := oracle.Generate[int64](r, d, oracle.Spec{N: 3 + r.IntN(3), AvgDegree: 1.5})
				if len(g.Arcs) > 18 {
					continue // 2^arcs sets are tried
				}
				verify(t, g, oracle.BruteForest(g))
				done++
				if done == 4 {
					break
				}
			}
			t.Logf("compared %d graphs", done)
			if done == 0 {
				t.Error("no graph was small enough to compare")
			}
		})
	}
}

// TestMSTMetamorphic checks the relations between the answers on a graph and on
// its transformations.
func TestMSTMetamorphic(t *testing.T) {
	testfw.Begin(t)
	for _, d := range domains[int64](oracle.DomainEmpty) {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			for range testfw.AtLeast(r, 3) {
				g := oracle.Generate[int64](r, d, oracle.Spec{N: 4 + r.IntN(10)})
				metamorphic(t, env, g)
			}
		})
	}
}

func metamorphic(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) {
	t.Helper()
	r := env.Rand()
	k := mustKruskal(t, g)
	p := mustPrim(t, g, g.Source)
	edges := int64(len(p.pairs()))
	total := func(what string, h *oracle.Graph[int64], root graph.NodeID, wantForest, wantTree int64) {
		t.Helper()
		if got := mustKruskal(t, h).Total; got != wantForest {
			t.Fatalf("%s: KruskalMST weighs %d, want %d\n%s", what, got, wantForest, g)
		}
		if got := mustPrim(t, h, root).Total; got != wantTree {
			t.Fatalf("%s: PrimMST from %d weighs %d, want %d\n%s", what, root, got, wantTree, g)
		}
	}

	c := int64(r.IntN(2001) - 1000)
	total("weights shifted", g.MapWeights(func(a oracle.Arc[int64]) int64 { return a.W + c }), g.Source,
		k.Total+c*int64(len(k.Edges)), p.Total+c*edges)
	total("edges duplicated", g.Duplicate(2+r.IntN(2)), g.Source, k.Total, p.Total)
	total("arcs reversed", g.Reverse(), g.Source, k.Total, p.Total)
	perm := oracle.RandomPerm(r, g.N)
	total("relabelled", g.Relabel(perm), perm[g.Source], k.Total, p.Total)
	spread, at := g.Interleave(r, 2, 3)
	total("ids interleaved", spread, at[g.Source], k.Total, p.Total)
	h := oracle.Generate[int64](r, oracle.DomainRecip, oracle.Spec{N: 6})
	total("disjoint union", g.Union(h), g.Source, k.Total+mustKruskal(t, h).Total, p.Total)

	// Trailing ids without an arc leave the answers unchanged, bit by bit.
	padded := g.Append(2, 3)
	if err := oracle.Identical(k, mustKruskal(t, padded)); err != nil {
		t.Fatalf("padded with isolated and ghost ids: KruskalMST: %v\n%s", err, g)
	}
	pp := mustPrim(t, padded, g.Source)
	if slices.Contains(pp.Found[g.N:], true) {
		t.Fatalf("PrimMST found an id without an arc: %v\n%s", pp.Found, padded)
	}
	pp.Parent, pp.Found = pp.Parent[:g.N], pp.Found[:g.N]
	if err := oracle.Identical(p, pp); err != nil {
		t.Fatalf("padded with isolated and ghost ids: PrimMST: %v\n%s", err, g)
	}

	// With distinct weights the forest is unique: a strictly increasing
	// transform keeps its edges, and both algorithms find the same ones.
	distinct := distinctWeights(env, g)
	square := distinct.MapWeights(func(a oracle.Arc[int64]) int64 { return a.W * a.W })
	want := mustKruskal(t, distinct).pairs()
	if got := mustKruskal(t, square).pairs(); !slices.Equal(got, want) {
		t.Fatalf("a strictly increasing transform changes the forest from %v to %v\n%s", want, got, distinct)
	}
	var prims [][2]graph.NodeID
	labels, comps := oracle.WCC(g)
	for i := range comps {
		prims = append(prims, mustPrim(t, distinct, graph.NodeID(slices.Index(labels, i))).pairs()...)
	}
	if prims = sorted(prims); !slices.Equal(prims, want) {
		t.Fatalf("unique forest: PrimMST finds %v, KruskalMST %v\n%s", prims, want, distinct)
	}
}

// distinctWeights returns g with the weights 1, 2, … in random order.
func distinctWeights(env *testfw.Env, g *oracle.Graph[int64]) *oracle.Graph[int64] {
	rank := env.Rand().Perm(len(g.Arcs))
	i := -1
	return g.MapWeights(func(oracle.Arc[int64]) int64 { i++; return int64(rank[i] + 1) })
}

// TestMSTDuels compares the plain entry points with the Ctx ones.
func TestMSTDuels(t *testing.T) {
	env := testfw.Begin(t)
	for _, d := range domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			g := oracle.Generate[float64](env.Rand(), d, oracle.Spec{})
			c := g.CSR(t).BuildSymmetric()
			oracle.Duel(t, oracle.Variant[tree[float64]]{Name: "PrimMSTCtx", Run: func(ctx context.Context) (tree[float64], error) { return prim(ctx, c, g.Source) }},
				oracle.Variant[tree[float64]]{Name: "PrimMST", Run: func(context.Context) (tree[float64], error) {
					p, f, w, err := search.PrimMST(c, g.Source)
					return tree[float64]{p, f, w}, err
				}})
			oracle.Duel(t, oracle.Variant[forest[float64]]{Name: "KruskalMSTCtx", Run: func(ctx context.Context) (forest[float64], error) { return kruskal(ctx, c) }},
				oracle.Variant[forest[float64]]{Name: "KruskalMST", Run: func(context.Context) (forest[float64], error) {
					e, w, err := search.KruskalMST(c)
					return forest[float64]{e, w}, err
				}})
		})
	}
}

func primStore[W oracle.Weight](root graph.NodeID) func(context.Context, storecsr.Source[W], storecsr.Filter, *memtrack.Account) (tree[W], error) {
	return func(ctx context.Context, src storecsr.Source[W], f storecsr.Filter, b *memtrack.Account) (tree[W], error) {
		p, found, w, err := search.PrimMSTStore(ctx, src, f, b, root)
		return tree[W]{p, found, w}, err
	}
}

func kruskalStore[W oracle.Weight](ctx context.Context, src storecsr.Source[W], f storecsr.Filter, b *memtrack.Account) (forest[W], error) {
	e, w, err := search.KruskalMSTStore(ctx, src, f, b)
	return forest[W]{e, w}, err
}

func storeRow[W oracle.StoreWeight](t *testing.T, d oracle.Domain) {
	env := testfw.Begin(t)
	ls := oracle.LoadStore(t, env, oracle.Generate[W](env.Rand(), d, oracle.Spec{}))
	root := ls.Graph.Source
	oracle.DuelStore(t, ls, search.ProjectUndirected,
		func(ctx context.Context, c *csr.CSR[W]) (tree[W], error) { return prim(ctx, c, root) }, primStore[W](root))
	oracle.DuelStore(t, ls, search.ProjectUndirected, kruskal[W], kruskalStore[W])
	want := oracle.MinimumForest(ls.Graph)
	k, err := kruskalStore(t.Context(), ls.CSRSource(nil), storecsr.Filter{}, oracle.NewAccount(t, 0))
	if err != nil || k.Total != want.Total || len(k.Edges) != want.Edges {
		t.Errorf("KruskalMSTStore: %d edges of total %v (error %v), want %d of %v\n%s", len(k.Edges), k.Total, err, want.Edges, want.Total, ls.Graph)
	}
	if d == oracle.DomainEmpty {
		return
	}
	for _, e := range []struct {
		name string
		run  func(context.Context, storecsr.Source[W], *memtrack.Account) error
	}{
		{"PrimMSTStore", func(ctx context.Context, src storecsr.Source[W], b *memtrack.Account) error {
			_, err := primStore[W](root)(ctx, src, storecsr.Filter{}, b)
			return err
		}},
		{"KruskalMSTStore", func(ctx context.Context, src storecsr.Source[W], b *memtrack.Account) error {
			_, err := kruskalStore(ctx, src, storecsr.Filter{}, b)
			return err
		}},
	} {
		(&oracle.Errors{
			Name:   e.name,
			Ctx:    func(ctx context.Context) error { return e.run(ctx, ls.CSRSource(nil), oracle.NewAccount(t, 0)) },
			Budget: func(ctx context.Context, b *memtrack.Account) error { return e.run(ctx, ls.CSRSource(nil), b) },
			Revoked: func(ctx context.Context) error {
				return e.run(ctx, ls.CSRSource(func() bool { return true }), oracle.NewAccount(t, 0))
			},
		}).Check(t)
	}
}

// TestMSTStores compares the store entry points with the CSR ones on the
// undirected projection and checks their error contract.
func TestMSTStores(t *testing.T) {
	testfw.Begin(t)
	for _, d := range []oracle.Domain{oracle.DomainEmpty, oracle.DomainLoop, oracle.DomainPar, oracle.DomainGhost, oracle.DomainNegW} {
		t.Run("int64/"+string(d), func(t *testing.T) { storeRow[int64](t, d) })
	}
	for _, d := range []oracle.Domain{oracle.DomainDisc, oracle.DomainZeroW, oracle.DomainRecip} {
		t.Run("float64/"+string(d), func(t *testing.T) { storeRow[float64](t, d) })
	}
}

// TestMSTGoldens compares both algorithms with networkx.
func TestMSTGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "mst")
	for _, f := range files {
		t.Run(f.Name, func(t *testing.T) {
			g := f.Graph(t)
			total, edges := f.Values.Float(t, "total"), f.Values.Int(t, "edges")
			k := mustKruskal(t, g)
			if k.Total != total || len(k.Edges) != edges {
				t.Errorf("KruskalMST: %d edges of total %v, networkx has %d of %v", len(k.Edges), k.Total, edges, total)
			}
			labels, comps := oracle.WCC(g)
			var primTotal float64
			primEdges := 0
			for i := range comps {
				p := mustPrim(t, g, graph.NodeID(slices.Index(labels, i)))
				primTotal += p.Total
				primEdges += len(p.pairs())
			}
			if primTotal != total || primEdges != edges {
				t.Errorf("PrimMST per component: %d edges of total %v, networkx has %d of %v", primEdges, primTotal, edges, total)
			}
		})
	}
	t.Logf("compared %d goldens", len(files))
}

// TestMSTErrors checks cancellation, its granularity and the refusal of
// non-finite weights.
func TestMSTErrors(t *testing.T) {
	r := testfw.Begin(t).Rand()
	c := oracle.Generate[float64](r, oracle.DomainCyc, oracle.Spec{}).CSR(t).BuildSymmetric()
	const refused = 6
	primBad, kruskalBad := make([]oracle.Refusal, 0, refused), make([]oracle.Refusal, 0, refused)
	for i := range refused {
		bad := oracle.Generate[float64](r, oracle.DomainNonFinite, oracle.Spec{})
		b := bad.CSR(t).BuildSymmetric()
		name := fmt.Sprintf("non-finite weights %d", i)
		primBad = append(primBad, oracle.Refusal{Name: name, Want: search.ErrInvalidInput, Run: func() error { _, err := prim(t.Context(), b, bad.Source); return err }})
		kruskalBad = append(kruskalBad, oracle.Refusal{Name: name, Want: search.ErrInvalidInput, Run: func() error { _, err := kruskal(t.Context(), b); return err }})
	}
	(&oracle.Errors{Name: "PrimMSTCtx", Ctx: func(ctx context.Context) error { _, err := prim(ctx, c, 0); return err }, Refused: primBad}).Check(t)
	(&oracle.Errors{Name: "KruskalMSTCtx", Ctx: func(ctx context.Context) error { _, err := kruskal(ctx, c); return err }, Refused: kruskalBad}).Check(t)

	const n = 10_000
	chain := &oracle.Graph[int64]{N: n}
	for i := range n - 1 {
		chain.Arcs = append(chain.Arcs, oracle.Arc[int64]{From: graph.NodeID(i), To: graph.NodeID(i + 1), W: int64(r.IntN(100))})
	}
	long := chain.CSR(t).BuildSymmetric()
	// Prim pops at least every node, Kruskal scans every edge of a tree after
	// one check before the sort.
	oracle.CheckPolls(t, n/oracle.GranularityOf("prim").Steps, func(ctx context.Context) error { _, err := prim(ctx, long, 0); return err })
	oracle.CheckPolls(t, 1+(n-1)/oracle.GranularityOf("kruskal").Steps, func(ctx context.Context) error { _, err := kruskal(ctx, long); return err })
}

// TestMSTDetector proves the certificate rejects a Kruskal that drops the
// lightest edge and completes the tree with a heavier one.
func TestMSTDetector(t *testing.T) {
	env := testfw.Begin(t)
	for range 10 {
		g := distinctWeights(env, oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 8}))
		lightest := slices.IndexFunc(g.Arcs, func(a oracle.Arc[int64]) bool { return a.W == 1 })
		k := mustKruskal(t, g.WithoutArc(lightest))
		err := oracle.CheckForest(g, k.arcs(), k.Total)
		if err == nil || !strings.Contains(err.Error(), "lighter than") {
			t.Fatalf("the forest without the lightest edge: error %v, want a cycle optimality violation\n%s", err, g)
		}
	}
}
