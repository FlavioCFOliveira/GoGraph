package community_test

import (
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// qTol allows for the rounding of two modularity sums of at most a few hundred
// terms below 1.
const qTol = 1e-12

// must fails the test when err is not nil, printing the input.
func must(t *testing.T, what string, input any, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v\n%v", what, err, input)
	}
}

// draw returns a graph of domain d with lo to hi ids. Weights are documented as
// ignored, so every domain is a valid input.
func draw(env *testfw.Env, d oracle.Domain, lo, hi int) *oracle.Graph[float64] {
	n := testfw.IntBetween(env.Rand(), lo, hi)
	if d == oracle.DomainBigID {
		n = min(n, 10)
	}
	return oracle.Generate[float64](env.Rand(), d, oracle.Spec{N: n})
}

func symmetric(t *testing.T, g *oracle.Graph[float64]) *csr.CSR[float64] {
	t.Helper()
	return g.CSR(t).BuildSymmetric()
}

// moved returns labels at the ids place maps the old ones to, and -1 at the
// other ids of [0, n).
func moved(labels []int, n int, place []graph.NodeID) []int {
	out := slices.Repeat([]int{oracle.GhostLabel}, n)
	for v, l := range labels {
		out[place[v]] = l
	}
	return out
}

// ---------------------------------------------------------------------------
// Leiden

// checkLeiden verifies what every Leiden partition guarantees.
func checkLeiden(t *testing.T, what string, g *oracle.Graph[float64], p community.Partition, gamma float64) (q float64) {
	t.Helper()
	must(t, what, g, oracle.CheckPartition(g, p.Community, p.NumCommunities, true, true))
	q = oracle.Modularity(g, p.Community, gamma)
	if single := oracle.Modularity(g, oracle.Singletons(g), gamma); q < single-qTol {
		t.Fatalf("%s: modularity %v below that of the singletons, %v\n%s", what, q, single, g)
	}
	return q
}

// TestLeiden checks the guarantees of Leiden on every domain, under random
// options, and the graph changes that must not change its answer.
func TestLeiden(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	runs, split := 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 12) {
				g := draw(env, d, 4, 64)
				c := symmetric(t, g)
				opts := community.DefaultLeidenOptions()
				if r.IntN(2) == 0 {
					opts = community.LeidenOptions{
						MaxIterations: testfw.IntBetween(r, 0, 3), MaxPasses: testfw.IntBetween(r, 0, 3),
						Resolution: testfw.Pick(r, []float64{0, 0.25, 0.7, 1.5, 4}),
					}
				}
				gamma := opts.Resolution
				if gamma == 0 {
					gamma = 1
				}
				p := community.Leiden(c, opts)
				checkLeiden(t, string(d), g, p, gamma)
				if p.NumCommunities > 1 && p.NumCommunities < g.LiveCount() {
					split++
				}
				must(t, "second run", g, oracle.Identical(p, community.Leiden(c, opts)))

				padded, place := g.Interleave(r, 2, 3)
				must(t, "padded", g, oracle.Identical(
					community.Partition{Community: moved(p.Community, padded.N, place), NumCommunities: p.NumCommunities},
					community.Leiden(symmetric(t, padded), opts)))
				// Doubling every arc scales each term of the gain by a power
				// of two, exactly.
				must(t, "doubled arcs", g, oracle.Identical(p, community.Leiden(symmetric(t, g.Duplicate(2)), opts)))
				h := g.Relabel(oracle.RandomPerm(r, g.N))
				checkLeiden(t, "relabelled", h, community.Leiden(symmetric(t, h), opts), gamma)
				runs += 5
			}
		})
	}
	t.Logf("%d runs, %d with a partition other than one community or the singletons", runs, split)
	if runs < 1000 || split < 50 {
		t.Errorf("%d runs, %d with a proper partition: too few", runs, split)
	}
}

// weighted returns g with integer weights from 1 to 4, at least one of them 4
// when g has an arc, and the multigraph that repeats every arc as often as its
// weight says, in another order. Both have the same weighted modularity.
func weighted(r *rand.Rand, g *oracle.Graph[float64]) (w, multi *oracle.Graph[float64]) {
	w = g.MapWeights(func(oracle.Arc[float64]) float64 { return float64(testfw.IntBetween(r, 1, 4)) })
	if len(w.Arcs) > 0 {
		w.Arcs[r.IntN(len(w.Arcs))].W = 4
	}
	multi = w.Clone()
	multi.Arcs = nil
	for _, a := range w.Arcs {
		for range int(a.W) {
			multi.Arcs = append(multi.Arcs, oracle.Arc[float64]{From: a.From, To: a.To, W: 1})
		}
	}
	return w, multi.ShuffleArcs(r)
}

// TestWeightedLeiden compares WeightedLeiden on integer weights with Leiden on
// the multigraph of repeated arcs, on every domain. The largest weight is 4, so
// the normalised weights and all their sums are exact, every gain is the one of
// the multigraph, and the two partitions must be identical.
func TestWeightedLeiden(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	runs, changed, bounded := 0, 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 6) {
				g, multi := weighted(r, draw(env, d, 4, testfw.Pick(r, []int{8, 64})))
				c, m := symmetric(t, g), symmetric(t, multi)
				// At the largest exponent the sum of two raw weights of 4
				// overflows; at the smallest the reciprocal of their sum does.
				scale := math.Ldexp(1, testfw.Pick(r, []int{-1074, testfw.IntBetween(r, -1000, 1000), 1021}))
				scaled := symmetric(t, g.MapWeights(func(a oracle.Arc[float64]) float64 { return a.W * scale }))
				for _, opts := range []community.LeidenOptions{
					community.DefaultLeidenOptions(),
					{
						MaxIterations: testfw.IntBetween(r, 0, 3), MaxPasses: testfw.IntBetween(r, 0, 3),
						Resolution: testfw.Pick(r, []float64{0, 0.25, 0.7, 1.5, 4}),
					},
				} {
					gamma := opts.Resolution
					if gamma == 0 {
						gamma = 1
					}
					p, err := community.WeightedLeiden(c, opts)
					must(t, "WeightedLeiden", g, err)
					must(t, "multigraph", g, oracle.Identical(community.Leiden(m, opts), p))
					q := checkLeiden(t, string(d), multi, p, gamma)
					if multi.LiveCount() <= 8 {
						if best := oracle.BestModularity(multi, gamma); q > best+qTol {
							t.Fatalf("weighted modularity %v above the optimum %v\n%s", q, best, g)
						}
						bounded++
					}
					again, err := community.WeightedLeidenCtx(t.Context(), c, opts)
					must(t, "WeightedLeidenCtx", g, err)
					must(t, "second run", g, oracle.Identical(p, again))
					again, err = community.WeightedLeiden(scaled, opts)
					must(t, "scaled weights", g, err)
					must(t, "scaled weights", g, oracle.Identical(p, again))
					if oracle.Identical(p, community.Leiden(c, opts)) != nil {
						changed++
					}
					runs++
				}
			}
		})
	}
	t.Logf("%d runs, %d with a partition other than the unweighted one, %d bounded by the optimum", runs, changed, bounded)
	if runs < 250 || changed < 50 || bounded < 50 {
		t.Errorf("%d runs, %d changed by the weights, %d bounded: too few", runs, changed, bounded)
	}
}

// TestLeidenOptimum bounds the modularity by the exact optimum over every
// partition, and logs how far the heuristic stays below it.
func TestLeidenOptimum(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	bounded, reached := 0, 0
	worst := 0.0
	check := func(g *oracle.Graph[float64], gamma float64) {
		opts := community.DefaultLeidenOptions()
		opts.Resolution = gamma
		q := checkLeiden(t, "Leiden", g, community.Leiden(symmetric(t, g), opts), gamma)
		best := oracle.BestModularity(g, gamma)
		if q > best+qTol {
			t.Fatalf("modularity %v above the optimum %v\n%s", q, best, g)
		}
		bounded++
		if best-q <= qTol {
			reached++
		}
		worst = max(worst, best-q)
	}
	for _, d := range oracle.Domains[float64](oracle.DomainEmpty) {
		for range testfw.AtLeast(r, 6) {
			g := draw(env, d, 4, 8)
			if g.LiveCount() > 8 {
				continue
			}
			check(g, testfw.Pick(r, []float64{1, 1, 0.5, 2}))
		}
	}
	check(draw(env, oracle.DomainDisc, 10, 10), 1)
	t.Logf("%d graphs, %d at the optimum, largest gap %.4f", bounded, reached, worst)
	if bounded < 60 || reached < bounded/2 {
		t.Errorf("%d graphs, %d at the optimum: too few", bounded, reached)
	}
}

// cliques returns k cliques of the given size joined into a tree by single
// bridges, and the clique of every id.
func cliques(r *rand.Rand, k, size int) (g *oracle.Graph[float64], planted []int) {
	g = &oracle.Graph[float64]{N: k * size}
	add := func(u, v int) {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: graph.NodeID(u), To: graph.NodeID(v), W: 1})
	}
	for c := range k {
		for i := range size {
			planted = append(planted, c)
			for j := range i {
				add(c*size+i, c*size+j)
			}
		}
		if c > 0 {
			add(r.IntN(c)*size+r.IntN(size), c*size+r.IntN(size))
		}
	}
	return g, planted
}

// TestLeidenPlantedCliques requires cliques joined by single bridges to be
// recovered exactly, under any numbering of the ids.
func TestLeidenPlantedCliques(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for k := 3; k <= 6; k++ {
		for size := 3; size <= 8; size++ {
			g, planted := cliques(r, k, size)
			perm := oracle.RandomPerm(r, g.N)
			h := g.Relabel(perm)
			p := community.Leiden(symmetric(t, h), community.DefaultLeidenOptions())
			checkLeiden(t, "Leiden", h, p, 1)
			must(t, "planted cliques", h, oracle.SamePartition(moved(planted, g.N, perm), p.Community))
		}
	}
}

// TestDetectsDisconnectedCommunity proves the certificate rejects a partition
// with a community of two cliques that no edge joins.
func TestDetectsDisconnectedCommunity(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 10) {
		g, _ := cliques(r, 4, 4) // a tree over four cliques leaves pairs unjoined
		p := community.Leiden(symmetric(t, g), community.DefaultLeidenOptions())
		checkLeiden(t, "Leiden", g, p, 1)
		joined := map[[2]int]bool{}
		for _, a := range g.Arcs {
			joined[[2]int{p.Community[a.From], p.Community[a.To]}] = true
			joined[[2]int{p.Community[a.To], p.Community[a.From]}] = true
		}
		rejected := 0
		for x := range p.NumCommunities {
			for y := range x {
				if joined[[2]int{x, y}] {
					continue
				}
				merged := slices.Clone(p.Community)
				for v, l := range merged {
					if l == x {
						merged[v] = y
					}
				}
				canon, k := oracle.CanonicalLabels(merged)
				if oracle.CheckPartition(g, canon, k, true, true) == nil {
					t.Errorf("the disconnected community %d∪%d of %v is accepted\n%s", x, y, p.Community, g)
				}
				rejected++
			}
		}
		if rejected == 0 {
			t.Errorf("no unjoined pair of communities in %v", p.Community)
		}
	}
}

// ---------------------------------------------------------------------------
// Label propagation

func rawLabels(t *testing.T, c *csr.CSR[float64], opts community.LabelPropagationOptions) []int {
	t.Helper()
	labels, err := community.LabelPropagationLabelsCtx(t.Context(), c, opts)
	must(t, "LabelPropagationLabelsCtx", c, err)
	return labels
}

// compacted numbers raw labels as LabelPropagation documents: 0..K-1 in
// ascending order of the raw label.
func compacted(raw []int) community.Partition {
	used := slices.DeleteFunc(slices.Clone(raw), func(l int) bool { return l < 0 })
	slices.Sort(used)
	used = slices.Compact(used)
	out := slices.Clone(raw)
	for v, l := range raw {
		if l >= 0 {
			out[v], _ = slices.BinarySearch(used, l)
		}
	}
	return community.Partition{Community: out, NumCommunities: len(used)}
}

// TestLabelPropagationSynchronous compares the raw labels with the Graphalytics
// definition of CDLP on every domain.
func TestLabelPropagationSynchronous(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, unsettled := 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 10) {
				g := draw(env, d, 4, 64)
				opts := community.LabelPropagationOptions{
					Mode: community.LabelPropagationSynchronous, MaxIterations: testfw.IntBetween(r, 0, 12), Seed: r.Uint64(),
				}
				iterations := opts.MaxIterations
				if iterations == 0 {
					iterations = 16 // the documented default
				}
				want := oracle.CDLP(g, iterations)
				if !slices.Equal(want, oracle.CDLP(g, iterations+1)) {
					unsettled++
				}
				check := func(what string, h *oracle.Graph[float64], want []int) {
					t.Helper()
					c := symmetric(t, h)
					must(t, what, h, oracle.Identical(want, rawLabels(t, c, opts)))
					must(t, what, h, oracle.Identical(compacted(want), community.LabelPropagation(c, opts)))
					compared++
				}
				check(string(d), g, want)
				check("duplicated arcs", g.Duplicate(testfw.IntBetween(r, 2, 3)), want)
				check("shuffled runs", g.ShuffleArcs(r), want)
				// An order-preserving renumbering keeps every tie.
				padded, place := g.Interleave(r, 2, 3)
				named := slices.Clone(want)
				for v, l := range named {
					if l >= 0 {
						named[v] = int(place[l])
					}
				}
				check("padded", padded, moved(named, padded.N, place))
			}
		})
	}
	t.Logf("%d comparisons, %d runs stopped by the iteration count", compared, unsettled)
	if compared < 700 || unsettled < 20 {
		t.Errorf("%d comparisons, %d runs stopped by the iteration count: too few", compared, unsettled)
	}
}

// TestLabelPropagationAsynchronous checks the certificates of the randomised
// mode: valid labels at every cap, and the stopping condition of Raghavan,
// Albert and Kumara under a cap no run of this size reaches.
func TestLabelPropagationAsynchronous(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	runs, seedDependent := 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 10) {
				g := draw(env, d, 4, 64)
				c := symmetric(t, g)
				for _, limit := range []int{0, 1, 5000} {
					opts := community.LabelPropagationOptions{MaxIterations: limit, Seed: r.Uint64()}
					raw := rawLabels(t, c, opts)
					must(t, "labels", g, oracle.CheckRawLabels(g, raw))
					if limit == 5000 {
						must(t, "stopping condition", g, oracle.CheckRAK(g, raw))
					}
					must(t, "equal seeds", g, oracle.Identical(raw, rawLabels(t, c, opts)))
					p := community.LabelPropagation(c, opts)
					must(t, "partition", g, oracle.Identical(compacted(raw), p))
					must(t, "partition", g, oracle.CheckPartition(g, p.Community, p.NumCommunities, false, false))
					must(t, "appended ids", g, oracle.Identical(
						append(slices.Clone(raw), -1, -1, -1), rawLabels(t, symmetric(t, g.Append(1, 2)), opts)))
					other := opts
					other.Seed++
					if !slices.Equal(raw, rawLabels(t, c, other)) {
						seedDependent++
					}
					runs++
				}
			}
		})
	}
	t.Logf("%d runs, %d changed with the seed", runs, seedDependent)
	if runs < 500 || seedDependent < 50 {
		t.Errorf("%d runs, %d changed with the seed: too few", runs, seedDependent)
	}
}

// TestLabelPropagationGraphalytics compares the synchronous mode with the CDLP
// reference output of the Graphalytics examples.
func TestLabelPropagationGraphalytics(t *testing.T) {
	env := testfw.Begin(t)
	for _, name := range []string{"example-directed", "example-undirected"} {
		t.Run(name, func(t *testing.T) {
			datasets.Require(t, env, name)
			p, err := datasets.Params(name)
			must(t, "parameters", name, err)
			a, err := datasets.Arcs(t.Context(), env, name)
			must(t, "arcs", name, err)
			opts, err := datasets.CDLPOptions(&p, a)
			must(t, "options", name, err)
			c, err := a.CSR()
			must(t, "CSR", name, err)
			ref, err := datasets.Reference(name, datasets.AlgoCDLP)
			must(t, "reference", name, err)
			labels := rawLabels(t, c.BuildSymmetric(), opts)
			must(t, "CDLP", name, datasets.ExactMatch(datasets.CDLPLabels(labels, a), ref.Ints))
		})
	}
}

// ---------------------------------------------------------------------------
// Goldens, variants, errors

// TestModularityGoldens checks the modularity this battery judges Leiden with
// against networkx on loop-free graphs, and logs Leiden next to networkx's
// Louvain, which bounds nothing.
func TestModularityGoldens(t *testing.T) {
	testfw.Begin(t)
	compared, atLeast := 0, 0
	for _, f := range golden.LoadFamily(t, "modularity") {
		g := f.Graph(t)
		must(t, f.ID(), g, oracle.WithinAbs([]float64{f.Values.Float(t, "q")}, []float64{oracle.Modularity(g, f.Params.Ints(t, "labels"), 1)}, qTol))
		q := checkLeiden(t, f.ID(), g, community.Leiden(symmetric(t, g), community.DefaultLeidenOptions()), 1)
		louvain := f.Values.Float(t, "louvain_q")
		t.Logf("%s: Leiden %.4f, networkx Louvain %.4f", f.ID(), q, louvain)
		if q >= louvain-qTol {
			atLeast++
		}
		compared++
	}
	t.Logf("%d comparisons, Leiden at least Louvain on %d", compared, atLeast)
}

// algorithm is one algorithm with its forms, bound to its options.
type algorithm struct {
	name  string
	plain func(c *csr.CSR[float64]) community.Partition
	ctx   func(ctx context.Context, c *csr.CSR[float64]) (community.Partition, error)
	store func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (community.Partition, error)
}

func algorithms(seed uint64) []algorithm {
	leiden := community.DefaultLeidenOptions()
	return []algorithm{
		{
			"leiden",
			func(c *csr.CSR[float64]) community.Partition { return community.Leiden(c, leiden) },
			func(ctx context.Context, c *csr.CSR[float64]) (community.Partition, error) {
				return community.LeidenCtx(ctx, c, leiden)
			},
			func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (community.Partition, error) {
				return community.LeidenStore(ctx, src, f, b, leiden)
			},
		},
		propagation("asynchronous", community.LabelPropagationOptions{MaxIterations: 9, Seed: seed}),
		propagation("synchronous", community.LabelPropagationOptions{MaxIterations: 9, Mode: community.LabelPropagationSynchronous}),
	}
}

func propagation(name string, opts community.LabelPropagationOptions) algorithm {
	return algorithm{
		name,
		func(c *csr.CSR[float64]) community.Partition { return community.LabelPropagation(c, opts) },
		func(ctx context.Context, c *csr.CSR[float64]) (community.Partition, error) {
			return community.LabelPropagationCtx(ctx, c, opts)
		},
		func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (community.Partition, error) {
			return community.LabelPropagationStore(ctx, src, f, b, opts)
		},
	}
}

// TestVariants duels the context and store forms with the plain ones, runs each
// algorithm from several goroutines on a shared CSR, and checks the error
// contract.
func TestVariants(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	stores := []*oracle.LoadedStore[float64]{
		oracle.LoadStore(t, env, draw(env, oracle.DomainGhost, 10, 20)),
		oracle.LoadStore(t, env, draw(env, oracle.DomainPar, 10, 20)),
	}
	planted, _ := cliques(r, 5, 5)
	shared := symmetric(t, planted)
	domains := []oracle.Domain{oracle.DomainEmpty, oracle.DomainIso, oracle.DomainLoop, oracle.DomainRecip, oracle.DomainSparse}
	inputs := make([]*csr.CSR[float64], len(domains), len(domains)+1)
	for i, d := range domains {
		inputs[i] = symmetric(t, draw(env, d, 8, 40))
	}
	inputs = append(inputs, shared)
	for _, a := range algorithms(r.Uint64()) {
		t.Run(a.name, func(t *testing.T) {
			for _, c := range inputs {
				got, err := a.ctx(t.Context(), c)
				must(t, "ctx", c, err)
				must(t, "ctx", c, oracle.Identical(a.plain(c), got))
			}
			want := a.plain(shared)
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 5 { // reuses the pooled buffers of other runs
						if err := oracle.Identical(want, a.plain(shared)); err != nil {
							t.Errorf("concurrent run: %v", err)
						}
					}
				}()
			}
			wg.Wait()

			for _, ls := range stores {
				oracle.DuelStore(t, ls, search.ProjectUndirected, a.ctx, a.store)
			}
			call := func(ctx context.Context, revoked func() bool, b *memtrack.Account) error {
				p, err := a.store(ctx, stores[1].CSRSource(revoked), storecsr.Filter{}, b)
				if err != nil && p.Community != nil {
					t.Errorf("a partition is returned with the error %v", err)
				}
				return err
			}
			(&oracle.Errors{
				Name:   a.name + " store",
				Ctx:    func(ctx context.Context) error { return call(ctx, nil, oracle.NewAccount(t, 0)) },
				Budget: func(ctx context.Context, b *memtrack.Account) error { return call(ctx, nil, b) },
				Revoked: func(ctx context.Context) error {
					return call(ctx, func() bool { return true }, oracle.NewAccount(t, 0))
				},
			}).Check(t)
			(&oracle.Errors{Name: a.name, Ctx: func(ctx context.Context) error { _, err := a.ctx(ctx, shared); return err }}).Check(t)
		})
	}
	if o := community.DefaultLeidenOptions(); o != (community.LeidenOptions{MaxIterations: 64, MaxPasses: 16, Resolution: 1}) {
		t.Errorf("Leiden defaults %+v", o)
	}
	if o := community.DefaultLabelPropagationOptions(); o != (community.LabelPropagationOptions{MaxIterations: 16}) {
		t.Errorf("label propagation defaults %+v", o)
	}
}

// TestCancellation counts the polls of the serial algorithms: one per pass of
// Leiden, one more before the weights are validated, and one per iteration of
// label propagation.
func TestCancellation(t *testing.T) {
	env := testfw.Begin(t)
	g, _ := cliques(env.Rand(), 4, 5)
	c := symmetric(t, g)
	// The first pass moves nodes, so a second one must run.
	oracle.CheckPolls(t, 2/oracle.GranularityOf("leiden").Steps, func(ctx context.Context) error {
		p, err := community.LeidenCtx(ctx, c, community.DefaultLeidenOptions())
		if err != nil && p.Community != nil {
			t.Errorf("a partition is returned with the error %v", err)
		}
		return err
	})
	oracle.CheckPolls(t, 1+2/oracle.GranularityOf("leiden").Steps, func(ctx context.Context) error {
		p, err := community.WeightedLeidenCtx(ctx, c, community.DefaultLeidenOptions())
		if err != nil && p.Community != nil {
			t.Errorf("a partition is returned with the error %v", err)
		}
		return err
	})
	// Two nodes exchange their labels for ever.
	pair := symmetric(t, &oracle.Graph[float64]{N: 2, Arcs: []oracle.Arc[float64]{{From: 0, To: 1}}})
	const iterations = 9
	opts := community.LabelPropagationOptions{MaxIterations: iterations, Mode: community.LabelPropagationSynchronous}
	oracle.CheckPolls(t, iterations/oracle.GranularityOf("label-propagation").Steps, func(ctx context.Context) error {
		labels, err := community.LabelPropagationLabelsCtx(ctx, pair, opts)
		if err != nil && labels != nil {
			t.Errorf("labels are returned with the error %v", err)
		}
		return err
	})
	oracle.CheckPolls(t, 2, func(ctx context.Context) error { // asynchronous: a sweep that changes labels, then one that does not
		_, err := community.LabelPropagationCtx(ctx, c, community.DefaultLabelPropagationOptions())
		return err
	})
}
