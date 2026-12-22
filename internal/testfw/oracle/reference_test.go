package oracle_test

import (
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
	"github.com/FlavioCFOliveira/GoGraph/search/flow"
)

// must fails the test when err is not nil, printing the input.
func must(t *testing.T, what string, input any, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v\n%v", what, err, input)
	}
}

func rats(x []*big.Rat) []float64 {
	out := make([]float64, len(x))
	for i, v := range x {
		out[i], _ = v.Float64()
	}
	return out
}

// TestClassicFacts checks the references against the closed-form answers of the
// classic shapes.
func TestClassicFacts(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	seen := map[int]int{}
	for range testfw.AtLeast(r, 60) {
		g := oracle.Generate[int64](r, oracle.DomainClassic, oracle.Spec{N: testfw.IntBetween(r, 4, 55)})
		f := g.Facts
		seen[f.Diameter]++
		if f.Diameter < 0 {
			continue
		}
		total, _ := oracle.Triangles(g)
		_, comps := oracle.WCC(g)
		core := slices.Max(oracle.Coreness(g))
		if d := oracle.Diameter(g); d != f.Diameter || int(total) != f.Triangles || comps != f.Components || core != f.Degeneracy {
			t.Errorf("%s: diameter %d, triangles %d, components %d, degeneracy %d; want %+v", f.Shape, d, total, comps, core, *f)
		}
		if d := oracle.Diameter(g); d == 1 {
			for v, b := range oracle.Betweenness(g.Symmetric()) {
				if b.Sign() != 0 {
					t.Errorf("%s: betweenness of %d is %s, want 0 in a complete graph", f.Shape, v, b)
				}
			}
		}
	}
	if len(seen) < 3 {
		t.Errorf("too few classic shapes drawn: %v", seen)
	}
}

// TestReferencesAgree checks references of one quantity that use different
// algorithms against each other.
func TestReferencesAgree(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, d := range oracle.Domains[int64](oracle.DomainEmpty, oracle.DomainOvf, oracle.DomainBigID) {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 3) {
				g := oracle.Generate[int64](r, d, oracle.Spec{N: testfw.IntBetween(r, 4, 9)})
				fw, ok := oracle.FloydWarshall(g)
				bf, ok2 := oracle.AllPairsBellmanFord(g)
				if ok != ok2 {
					t.Fatalf("negative cycle verdicts %t and %t\n%s", ok, ok2, g)
				}
				if ok {
					must(t, "FloydWarshall and BellmanFord", g, oracle.SameMatrix(fw, bf.At))
					must(t, "CheckAPSP", g, oracle.CheckAPSP(g, fw.At))
				}
				if len(g.Arcs) <= 14 {
					a, b := oracle.MinimumForest(g), oracle.BruteForest(g)
					if a.Total != b.Total || a.Edges != b.Edges || !slices.Equal(a.TreeTotal, b.TreeTotal) {
						t.Fatalf("spanning forests %+v and %+v\n%s", a, b, g)
					}
				}
				must(t, "Blocks, Bridges, ArticulationPoints", g,
					oracle.CheckBlocks(g, oracle.Blocks(g), oracle.Bridges(g), oracle.ArticulationPoints(g)))
				must(t, "Coreness", g, oracle.CheckCoreness(g, oracle.Coreness(g)))
				total, per := oracle.Triangles(g)
				must(t, "Triangles", g, oracle.CheckTriangles(g, total, per))
				must(t, "BFS", g, oracle.CheckBFS(g, g.Source, oracle.BFS(g, g.Source)))
				must(t, "DFS", g, oracle.CheckDFS(g, g.Source, oracle.DFS(g, g.Source)))
				must(t, "SCC", g, oracle.CheckSCC(g, oracle.SCC(g)))
				labels, k := oracle.WCC(g)
				must(t, "WCC", g, oracle.CheckWCC(g, labels, k))
				must(t, "Betweenness", g, oracle.CheckBetweenness(g, rats(oracle.Betweenness(g))))
				unit := g.MapWeights(func(oracle.Arc[int64]) int64 { return 1 })
				for v, w := range oracle.WeightedBetweenness(unit) {
					if w.Cmp(oracle.Betweenness(g)[v]) != 0 {
						t.Fatalf("betweenness of %d: %s with unit weights, %s without\n%s", v, w, oracle.Betweenness(g)[v], g)
					}
				}
			}
		})
	}
}

// TestLinearReferences checks the linear-algebra references against exact
// arithmetic and against each other.
func TestLinearReferences(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const d = 0.85
	for _, dom := range oracle.NonNegativeDomains[int64](oracle.DomainEmpty, oracle.DomainSingle, oracle.DomainBigID) {
		g := oracle.Generate[int64](r, dom, oracle.Spec{N: testfw.IntBetween(r, 4, 10)})
		x, err := oracle.PageRank(g, d)
		must(t, "PageRank", g, err)
		exact, err := oracle.PageRankRat(g, d)
		must(t, "PageRankRat", g, err)
		must(t, "PageRank and PageRankRat", g, oracle.WithinRat(exact, x, 1e-13))
		must(t, "CheckPageRank", g, oracle.CheckPageRank(g, d, 0, x))

		s := g.Symmetric()
		perron, gap := oracle.Perron(g)
		if gap > 1e-3 {
			if _, res := oracle.Rayleigh(s, perron); res > 1e-10 {
				t.Errorf("%s: Rayleigh residual %g of the Jacobi eigenvector\n%s", dom, res, g)
			}
		}
		if gap > 0.5 {
			must(t, "Perron and PowerEigenvector", g, oracle.WithinAbs(perron, oracle.PowerEigenvector(s, 2000), 1e-9))
		}
		alpha := oracle.KatzAlpha(g)
		katz, err := oracle.Katz(g, alpha, 1)
		must(t, "Katz", g, err)
		must(t, "CheckKatz", g, oracle.CheckKatz(g, alpha, 1e-12, katz))
	}
}

// TestFlowReferences checks the flow references against brute force.
func TestFlowReferences(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 40) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: testfw.IntBetween(r, 2, 8), MaxCost: 12, NegativeCosts: i%2 == 0, Simple: i%3 == 0})
		value, flows := oracle.MaxFlow(n)
		must(t, "MaxFlow", n, oracle.CheckFlow(n, flows, value))
		if cut := oracle.MinCut(n); cut != value {
			t.Fatalf("maximum flow %d, minimum cut %d\n%+v", value, cut, n)
		}
		v, cost, ok := oracle.MinCostFlow(n)
		if !ok || v != value {
			t.Fatalf("minimum-cost flow of value %d (ok %t), maximum %d\n%+v", v, ok, value, n)
		}
		if _, back, _ := oracle.MinCostFlow(n.Reverse()); back != cost {
			t.Fatalf("cost %d, %d on the reversed network\n%+v", cost, back, n)
		}
		g := oracle.Generate[int64](r, testfw.Pick(r, []oracle.Domain{oracle.DomainPar, oracle.DomainDisc, oracle.DomainHub, oracle.DomainEmpty}), oracle.Spec{N: 8})
		w := oracle.WeightMatrix(g)
		if a, b := oracle.GlobalMinCut(w, g.N), oracle.GlobalMinCutByFlow(w, g.N); a != b {
			t.Fatalf("global cuts %d and %d\n%s", a, b, g)
		}
	}
}

// TestConventionsAgainstProduction runs the production algorithms once per
// domain and judges them with the oracles: it proves that the conventions
// encoded here — vertex counts, projections, ghost values, sentinels — are
// GoGraph's. The batteries of internal/testfw/algo test the algorithms.
func TestConventionsAgainstProduction(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, d := range oracle.NonNegativeDomains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 2) {
				n := testfw.IntBetween(r, 4, 12)
				g := oracle.Generate[float64](r, d, oracle.Spec{N: n, Weights: oracle.WeightPositive})
				traversalConventions(t, g)
				centralityConventions(t, g)
				structureConventions(t, r, g)
			}
		})
	}
}

func traversalConventions(t *testing.T, g *oracle.Graph[float64]) {
	t.Helper()
	c := g.CSR(t)
	record := func(run func(visit func(graph.NodeID, int) bool)) []oracle.Visit {
		var seq []oracle.Visit
		run(func(v graph.NodeID, depth int) bool {
			seq = append(seq, oracle.Visit{Node: v, Depth: depth})
			return true
		})
		return seq
	}
	bfs := record(func(v func(graph.NodeID, int) bool) { search.BFS(c, g.Source, v) })
	if !slices.Equal(bfs, oracle.BFS(g, g.Source)) {
		t.Fatalf("BFS %v, want %v\n%s", bfs, oracle.BFS(g, g.Source), g)
	}
	dfs := record(func(v func(graph.NodeID, int) bool) { search.DFS(c, g.Source, v) })
	if !slices.Equal(dfs, oracle.DFS(g, g.Source)) {
		t.Fatalf("DFS %v, want %v\n%s", dfs, oracle.DFS(g, g.Source), g)
	}
	must(t, "BFS", g, oracle.CheckBFS(g, g.Source, bfs))
	must(t, "DFS", g, oracle.CheckDFS(g, g.Source, dfs))
	order, err := search.TopologicalSort(c)
	if (err == nil) != oracle.IsAcyclic(g) {
		t.Fatalf("TopologicalSort: error %v, acyclic %t\n%s", err, oracle.IsAcyclic(g), g)
	}
	if err == nil {
		must(t, "TopologicalSort", g, oracle.CheckTopologicalOrder(g, order))
	}
	classes := search.TarjanSCC(c)
	must(t, "TarjanSCC", g, oracle.CheckSCC(g, classes))
	must(t, "TarjanSCC", g, oracle.SameClasses(oracle.SCC(g), classes))
	labels, k, err := search.WCC(c)
	must(t, "WCC", g, err)
	must(t, "WCC", g, oracle.CheckWCC(g, labels, k))
	must(t, "TransitiveClosure", g, oracle.CheckClosure(g, search.TransitiveClosure(c).Reachable))
	lo, hi, exact := search.Diameter(c.BuildSymmetric())
	if !exact {
		t.Fatalf("Diameter is not exact")
	}
	must(t, "Diameter", g, oracle.CheckDiameterBounds(lo, hi, exact, oracle.Diameter(g)))
	if g.N == 0 {
		return
	}
	dist, parent, found := make([]float64, g.N), make([]graph.NodeID, g.N), make([]bool, g.N)
	must(t, "DijkstraInto", g, search.DijkstraInto(t.Context(), c, g.Source, dist, parent, found))
	must(t, "DijkstraInto", g, oracle.CheckSSSP(g, g.Source, dist, parent, found))
	apsp, err := search.FloydWarshallCtx(t.Context(), c)
	must(t, "FloydWarshall", g, err)
	must(t, "FloydWarshall", g, oracle.CheckAPSP(g, apsp.At))
	path, cost, err := search.BidirectionalDijkstra(c, g.Source, g.Target)
	if ref, _ := oracle.BellmanFord(g, g.Source); (err == nil) != ref.Reached[g.Target] {
		t.Fatalf("BidirectionalDijkstra: error %v, reachable %t", err, ref.Reached[g.Target])
	} else if err == nil {
		must(t, "BidirectionalDijkstra", g, oracle.CheckPath(g, g.Source, g.Target, path, cost))
	}
	small := g.Simple(false)
	for _, k := range []int{0, 1, 5} {
		if len(small.Arcs) > 40 {
			break // the exhaustive reference is exponential
		}
		all, complete := oracle.SimplePaths(small, g.Source, g.Target, 100_000)
		if !complete {
			break
		}
		got := make([]oracle.Path[float64], 0, k)
		for _, p := range search.YenKShortest(small.CSR(t), g.Source, g.Target, k) {
			got = append(got, oracle.Path[float64]{Nodes: p.Nodes, Cost: p.Cost})
		}
		must(t, "YenKShortest", small, oracle.CheckKPaths(all, k, got))
	}
}

func centralityConventions(t *testing.T, g *oracle.Graph[float64]) {
	t.Helper()
	c := g.CSR(t)
	must(t, "Closeness", g, oracle.Identical(oracle.Closeness(g), centrality.Closeness(c)))
	must(t, "Harmonic", g, oracle.WithinRel(oracle.Harmonic(g), centrality.Harmonic(c), oracle.HarmonicTol(g.N)))
	b := centrality.Betweenness(c)
	must(t, "Betweenness", g, oracle.WithinRat(oracle.Betweenness(g), b, 1e-12))
	must(t, "Betweenness", g, oracle.CheckBetweenness(g, b))
	positive := g.MapWeights(func(a oracle.Arc[float64]) float64 { // the zero-weight domains are refused
		if a.W == 0 {
			return 1
		}
		return a.W
	})
	wb, err := centrality.WeightedBetweenness(positive.CSR(t))
	must(t, "WeightedBetweenness", positive, err)
	must(t, "WeightedBetweenness", positive, oracle.WithinRat(oracle.WeightedBetweenness(positive), wb, 1e-12))
	const tol = 1e-12
	opts := centrality.DefaultPageRankOptions()
	opts.Tolerance, opts.MaxIterations = tol, 10_000
	pr, _, err := centrality.PageRank(c, opts)
	must(t, "PageRank", g, err)
	must(t, "PageRank", g, oracle.CheckPageRank(g, opts.Damping, tol, pr))
	if len(g.Arcs) > 0 {
		exact, err := oracle.PageRank(g, opts.Damping)
		must(t, "PageRank", g, err)
		must(t, "PageRank", g, oracle.WithinL1(exact, pr, oracle.PageRankStepBound(opts.Damping, tol)+1e-12))
	}
	if g.N > 0 {
		push := centrality.DefaultPPRPushOptions()
		p, err := centrality.PersonalisedPushPageRank(c, g.Source, push)
		must(t, "PersonalisedPushPageRank", g, err)
		exact, err := oracle.PersonalisedPageRank(g, push.Damping, g.Source)
		must(t, "PersonalisedPageRank", g, err)
		must(t, "PersonalisedPushPageRank", g, oracle.CheckPush(g, g.Source, push.Epsilon, p, exact))
	}
	katz, _, err := centrality.Katz(c, centrality.KatzOptions{Beta: 1, MaxIterations: 1000, Tolerance: 1e-14})
	must(t, "Katz", g, err)
	if len(g.Arcs) > 0 {
		want, err := oracle.Katz(g, oracle.KatzAlpha(g), 1)
		must(t, "Katz", g, err)
		must(t, "Katz", g, oracle.WithinAbs(want, katz, 1e-10))
		must(t, "Katz", g, oracle.CheckKatz(g, oracle.KatzAlpha(g), 1e-10, katz))
	}
	if perron, gap := oracle.Perron(g); gap > 0.5 && !math.IsInf(gap, 1) {
		x, _, err := centrality.Eigenvector(c.BuildSymmetric(), centrality.EigenvectorOptions{MaxIterations: 100_000, Tolerance: 1e-14})
		must(t, "Eigenvector", g, err)
		must(t, "Eigenvector", g, oracle.CheckEigenvector(g.Symmetric(), 1e-9, x))
		must(t, "Eigenvector", g, oracle.WithinAbs(perron, x, 1e-9))
	}
}

func structureConventions(t *testing.T, r *rand.Rand, g *oracle.Graph[float64]) {
	t.Helper()
	c := g.CSR(t)
	s := c.BuildSymmetric()
	core := search.KCore(s)
	must(t, "KCore", g, oracle.Identical(oracle.Coreness(g), core))
	must(t, "KCore", g, oracle.CheckCoreness(g, core))
	simple := g.Simple(true)
	total, per := search.CountTriangles(simple.CSR(t).BuildSymmetric())
	want, wantPer := oracle.Triangles(simple)
	if total != want {
		t.Fatalf("CountTriangles %d, want %d\n%s", total, want, simple)
	}
	must(t, "CountTriangles", simple, oracle.Identical(wantPer, per))
	bcc := search.HopcroftTarjanBCC(s)
	must(t, "HopcroftTarjanBCC", g, oracle.CheckBlocks(g, bcc.Components, bcc.Bridges, bcc.Articulation))
	edges, weight, err := search.KruskalMST(s)
	must(t, "KruskalMST", g, err)
	tree := make([]oracle.Arc[float64], 0, len(edges))
	for _, e := range edges {
		tree = append(tree, oracle.Arc[float64]{From: e.From, To: e.To, W: e.Weight})
	}
	must(t, "KruskalMST", g, oracle.CheckForest(g, tree, weight))
	if g.N > 0 {
		parent, found, treeWeight, err := search.PrimMST(s, g.Source)
		must(t, "PrimMST", g, err)
		must(t, "PrimMST", g, oracle.CheckTree(g, g.Source, parent, found, treeWeight))
		if treeWeight != oracle.MinimumForest(g).TreeTotal[g.Source] {
			t.Fatalf("PrimMST weighs %v, want %v\n%s", treeWeight, oracle.MinimumForest(g).TreeTotal[g.Source], g)
		}
	}
	trail, err := search.Hierholzer(c)
	verdict := oracle.DirectedEuler(g)
	if (err == nil) != verdict.Trail {
		t.Fatalf("Hierholzer: error %v, verdict %+v\n%s", err, verdict, g)
	}
	if err == nil {
		must(t, "Hierholzer", g, oracle.CheckTrail(g, trail, false))
	}
	trail, err = search.HierholzerUndirected(s)
	verdict = oracle.UndirectedEuler(g)
	if (err == nil) != verdict.Trail {
		t.Fatalf("HierholzerUndirected: error %v, verdict %+v\n%s", err, verdict, g)
	}
	if err == nil {
		must(t, "HierholzerUndirected", g, oracle.CheckTrail(g, trail, true))
	}
	for _, left := range []int{g.NLeft, g.N, r.IntN(g.N + 1)} {
		m := search.HopcroftKarp(c, left)
		must(t, "HopcroftKarp", g, oracle.CheckMatching(g, left, m.MatchL, m.MatchR, m.Size))
		if size := oracle.MaxMatching(g, left); size != m.Size {
			t.Fatalf("HopcroftKarp size %d, want %d\n%s", m.Size, size, g)
		}
	}
	leiden := community.Leiden(s, community.DefaultLeidenOptions())
	must(t, "Leiden", g, oracle.CheckPartition(g, leiden.Community, leiden.NumCommunities, true, true))
	if g.LiveCount() <= 7 {
		if q, best := oracle.Modularity(g, leiden.Community, 1), oracle.BestModularity(g, 1); q > best+1e-12 {
			t.Fatalf("Leiden modularity %v above the optimum %v\n%s", q, best, g)
		}
	}
	iterations := r.IntN(6) + 1
	labels, err := community.LabelPropagationLabelsCtx(t.Context(), s,
		community.LabelPropagationOptions{MaxIterations: iterations, Mode: community.LabelPropagationSynchronous})
	must(t, "LabelPropagation", g, err)
	must(t, "LabelPropagation (synchronous)", g, oracle.Identical(oracle.CDLP(g, iterations), labels))
	labels, err = community.LabelPropagationLabelsCtx(t.Context(), s,
		community.LabelPropagationOptions{MaxIterations: 5000, Seed: r.Uint64()})
	must(t, "LabelPropagation", g, err)
	must(t, "LabelPropagation (asynchronous)", g, oracle.CheckRAK(g, labels))
}

// TestFlowConventionsAgainstProduction is TestConventionsAgainstProduction for
// flows, cuts and assignments.
func TestFlowConventionsAgainstProduction(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	network := func(n *oracle.Network) *flow.Network {
		g := flow.NewNetwork(n.N)
		for _, e := range n.Edges {
			g.AddEdge(e.From, e.To, e.Cap)
		}
		return g
	}
	for range testfw.AtLeast(r, 30) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: testfw.IntBetween(r, 2, 10), MaxCost: 9, NegativeCosts: true})
		value, _ := oracle.MaxFlow(n)
		if got := flow.MaxFlow(network(n), n.Src, n.Sink); got != value {
			t.Fatalf("MaxFlow %d, want %d\n%+v", got, value, n)
		}
		costs := flow.NewCostNetwork(n.N)
		for _, e := range n.Edges {
			costs.AddCostEdge(e.From, e.To, e.Cap, e.Cost)
		}
		_, cost, _ := oracle.MinCostFlow(n)
		if f, c, err := flow.MinCostMaxFlowCtx(t.Context(), costs, n.Src, n.Sink); err != nil || f != value || c != cost {
			t.Fatalf("MinCostMaxFlow (%d, %d, %v), want (%d, %d)\n%+v", f, c, err, value, cost, n)
		}
		g := oracle.Generate[int64](r, oracle.DomainHub, oracle.Spec{N: testfw.IntBetween(r, 3, 9)})
		w := oracle.WeightMatrix(g)
		cut, err := flow.StoerWagnerCtx(t.Context(), w, g.N)
		must(t, "StoerWagner", g, err)
		must(t, "StoerWagner", g, oracle.CheckGlobalCut(w, g.N, cut.A, cut.B, cut.Weight))
		if want := oracle.GlobalMinCut(w, g.N); cut.Weight != want {
			t.Fatalf("StoerWagner %d, want %d\n%s", cut.Weight, want, g)
		}
		rows := testfw.IntBetween(r, 1, 6)
		m := oracle.RandomCosts(r, rows, testfw.IntBetween(r, rows, 7))
		a, err := search.Hungarian(m.Cost, m.N, m.M)
		must(t, "Hungarian", m, err)
		must(t, "Hungarian", m, oracle.CheckAssignment(m, a.RowToCol, a.TotalCost))
		if best := oracle.BestAssignment(m); best != a.TotalCost {
			t.Fatalf("Hungarian %v, want %v\n%+v", a.TotalCost, best, m)
		}
	}
	for _, c := range oracle.CapacityCases() {
		got, err := flow.MaxFlowCtx(t.Context(), network(c.Net), c.Net.Src, c.Net.Sink)
		if c.Overflow != (err != nil) || got != c.Value {
			t.Errorf("%s: %d, %v; want %d, overflow %t", c.Name, got, err, c.Value, c.Overflow)
		}
	}
}

// TestTrails checks the trail enumerator on a hand-computed multigraph:
// 0→1 twice (types 0 and 1), 1→2, 2→0 and a loop at 1.
func TestTrails(t *testing.T) {
	testfw.Begin(t)
	g := &oracle.Graph[int64]{N: 3, Arcs: []oracle.Arc[int64]{
		{From: 0, To: 1}, {From: 0, To: 1, Type: 1}, {From: 1, To: 2}, {From: 2, To: 0}, {From: 1, To: 1},
	}}
	count := func(spec oracle.TrailSpec) int {
		n := 0
		oracle.Trails(g, 0, &spec, func(oracle.Trail) bool { n++; return true })
		return n
	}
	for _, c := range []struct {
		name string
		spec oracle.TrailSpec
		want int
	}{
		{"zero length", oracle.TrailSpec{Max: 0}, 1},
		{"out, one step", oracle.TrailSpec{Min: 1, Max: 1}, 2},
		{"in, one step", oracle.TrailSpec{Dir: oracle.Incoming, Min: 1, Max: 1}, 1},
		{"both, one step", oracle.TrailSpec{Dir: oracle.Both, Min: 1, Max: 1}, 3},
		{"out, two steps", oracle.TrailSpec{Min: 2, Max: 2}, 4},
		{"typed", oracle.TrailSpec{Types: []int{1}, Min: 1, Max: 5}, 1},
		{"excluded", oracle.TrailSpec{Min: 1, Max: 1, Exclude: func(k int) bool { return k == 0 }}, 1},
	} {
		if got := count(c.spec); got != c.want {
			t.Errorf("%s: %d trails, want %d", c.name, got, c.want)
		}
	}
	length, all := oracle.ShortestTrails(g, 0, 2, &oracle.TrailSpec{Min: 1, Max: 5})
	if length != 2 || oracle.SameBag([][]int{{1, 2}, {0, 2}}, all) != nil {
		t.Errorf("shortest trails of length %d: %v, want {0,2} and {1,2}", length, all)
	}
	if length, _ := oracle.ShortestTrails(g, 2, 1, &oracle.TrailSpec{Types: []int{7}, Min: 1, Max: 5}); length != -1 {
		t.Errorf("length %d without an admissible trail, want -1", length)
	}
}
