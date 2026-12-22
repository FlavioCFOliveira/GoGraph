package spectral_test

import (
	"context"
	"math"
	"path/filepath"
	"runtime"
	"slices"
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
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/extern"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
)

// rounding is the allowance for floating-point rounding added to a derived
// tolerance: scores are at most 1 and the direct solutions are accurate to 1e-13
// (oracle's own tests compare them with exact arithmetic).
const rounding = 1e-12

// fixed returns options that stop on the iteration count alone.
func fixed(iterations int) centrality.PageRankOptions {
	return centrality.PageRankOptions{Damping: 0.85, MaxIterations: iterations, Tolerance: math.SmallestNonzeroFloat64}
}

// mapped writes c to a file and opens it.
func mapped(t *testing.T, env *testfw.Env, c *csr.CSR[float64]) *csrfile.Reader {
	t.Helper()
	path := filepath.Join(env.TempDir(), "g.csr")
	if _, err := csrfile.WriteToFile(path, c); err != nil {
		t.Fatalf("write the csrfile: %v", err)
	}
	r, err := csrfile.Open(path)
	if err != nil {
		t.Fatalf("open the csrfile: %v", err)
	}
	env.CloseAfter(r)
	return r
}

// TestPageRankReference compares PageRank, in memory and semi-external, with the
// direct solution of its linear system on every domain, and with the solutions
// of transformed graphs.
func TestPageRankReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, dangling, rational := 0, 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for i := range testfw.AtLeast(r, 4) {
				g := draw(env, d, 4, 30)
				if i == 0 && d == oracle.DomainCyc {
					g = draw(env, d, 180, 200)
				}
				opts := centrality.PageRankOptions{
					Damping: testfw.Pick(r, []float64{0.85, 0.5, 0.95}), MaxIterations: 100_000,
					Tolerance: testfw.Pick(r, []float64{1e-6, 1e-12}),
				}
				tol := oracle.PageRankStepBound(opts.Damping, opts.Tolerance) + rounding
				exact := make([]float64, g.N)
				if len(g.Arcs) > 0 {
					var err error
					exact, err = oracle.PageRank(g, opts.Damping)
					must(t, "reference", g, err)
				}
				check := func(what string, h *oracle.Graph[float64], want []float64) []float64 {
					t.Helper()
					got, iters, err := centrality.PageRank(h.CSR(t), opts)
					must(t, what, h, err)
					if iters >= opts.MaxIterations {
						t.Fatalf("%s: no convergence in %d iterations\n%s", what, iters, h)
					}
					must(t, what, h, oracle.CheckPageRank(h, opts.Damping, opts.Tolerance, got))
					must(t, what, h, oracle.WithinL1(want, got, tol))
					compared++
					return got
				}
				got := check(string(d), g, exact)
				for v, out := range g.Out() {
					if len(out) == 0 && got[v] > 0 {
						dangling++
						break
					}
				}
				if len(g.Arcs) > 0 && g.LiveCount() <= 10 {
					rat, err := oracle.PageRankRat(g, opts.Damping)
					must(t, "rational reference", g, err)
					must(t, "rational reference", g, oracle.WithinRat(rat, got, tol))
					rational++
				}

				check("duplicated arcs", g.Duplicate(testfw.IntBetween(r, 2, 4)), exact)
				perm := oracle.RandomPerm(r, g.N)
				check("relabelled", g.Relabel(perm), moved(exact, g.N, perm))
				padded, place := g.Interleave(r, testfw.IntBetween(r, 0, 3), testfw.IntBetween(r, 1, 3))
				check("padded", padded, moved(exact, padded.N, place))

				file := mapped(t, env, g.CSR(t))
				ext, iters, err := extern.PageRank(file, extern.PageRankOptions{
					Damping: opts.Damping, MaxIterations: opts.MaxIterations, Tolerance: opts.Tolerance,
				})
				must(t, "extern", g, err)
				if iters >= opts.MaxIterations {
					t.Fatalf("extern: no convergence\n%s", g)
				}
				must(t, "extern", g, oracle.CheckPageRank(g, opts.Damping, opts.Tolerance, ext))
				must(t, "extern", g, oracle.WithinL1(exact, ext, tol))
				must(t, "extern against in-memory", g,
					oracle.WithinL1(got, ext, oracle.PageRankRestartTol(opts.Damping, opts.Tolerance)+rounding))
				compared++
			}
		})
	}
	t.Logf("%d comparisons, %d graphs with a dangling node, %d against the rational reference", compared, dangling, rational)
	if compared < 400 || dangling < 20 || rational < 10 {
		t.Errorf("%d comparisons, %d graphs with a dangling node, %d against the rational reference: too few", compared, dangling, rational)
	}
}

// TestPageRankUnion checks that, without dangling nodes, the score of a disjoint
// union is that of each part scaled by its share of the live nodes.
func TestPageRankUnion(t *testing.T) {
	env := testfw.Begin(t)
	opts := centrality.PageRankOptions{Damping: 0.85, MaxIterations: 10_000, Tolerance: 1e-12}
	for range testfw.AtLeast(env.Rand(), 10) {
		// A symmetric graph has no dangling node.
		a, b := draw(env, oracle.DomainCyc, 3, 20), draw(env, oracle.DomainPar, 4, 20).Symmetric()
		la, lb := float64(a.LiveCount()), float64(b.LiveCount())
		var want []float64
		for _, part := range []struct {
			g     *oracle.Graph[float64]
			share float64
		}{{a, la / (la + lb)}, {b, lb / (la + lb)}} {
			x, _, err := centrality.PageRank(part.g.CSR(t), opts)
			must(t, "part", part.g, err)
			for _, s := range x {
				want = append(want, s*part.share)
			}
		}
		got, _, err := centrality.PageRank(a.Union(b).CSR(t), opts)
		must(t, "union", a.Union(b), err)
		must(t, "union", a.Union(b), oracle.WithinL1(want, got, oracle.PageRankRestartTol(opts.Damping, opts.Tolerance)+rounding))
	}
}

// TestPageRankOptions checks the defaults, the iteration cap and the refused
// options of every PageRank form.
func TestPageRankOptions(t *testing.T) {
	env := testfw.Begin(t)
	g := draw(env, oracle.DomainDAG, 12, 20)
	c := g.CSR(t)
	file := mapped(t, env, c)
	ranker := centrality.NewPageRanker(c)
	forms := map[string]func(ctx context.Context, o centrality.PageRankOptions) (scored, error){
		"PageRank": func(_ context.Context, o centrality.PageRankOptions) (scored, error) {
			return pack(centrality.PageRank(c, o))
		},
		"PageRankCtx": func(ctx context.Context, o centrality.PageRankOptions) (scored, error) {
			return pack(centrality.PageRankCtx(ctx, c, o))
		},
		"Run": func(ctx context.Context, o centrality.PageRankOptions) (scored, error) {
			return pack(ranker.Run(ctx, o))
		},
		"RunFrom": func(ctx context.Context, o centrality.PageRankOptions) (scored, error) {
			return pack(ranker.RunFrom(ctx, o, nil))
		},
		"extern": func(ctx context.Context, o centrality.PageRankOptions) (scored, error) {
			return pack(extern.PageRankCtx(ctx, file, extern.PageRankOptions{Damping: o.Damping, MaxIterations: o.MaxIterations, Tolerance: o.Tolerance}))
		},
	}
	if d := extern.DefaultPageRankOptions(); d.Damping != 0.85 || d.MaxIterations != 100 || d.Tolerance != 1e-6 {
		t.Errorf("extern defaults %+v", d)
	}
	for name, run := range forms {
		t.Run(name, func(t *testing.T) {
			zero, err := run(t.Context(), centrality.PageRankOptions{})
			must(t, "zero options", g, err)
			zero.Score = slices.Clone(zero.Score) // a PageRanker reuses it
			def, err := run(t.Context(), centrality.DefaultPageRankOptions())
			must(t, "default options", g, err)
			must(t, "zero options are the defaults", g, oracle.Identical(def, zero))

			capped, err := run(t.Context(), fixed(3))
			must(t, "iteration cap", g, err)
			if capped.Iters != 3 {
				t.Errorf("%d iterations, want the cap of 3", capped.Iters)
			}
			var sum float64
			for _, x := range capped.Score {
				sum += x
			}
			if math.Abs(sum-1) > rounding {
				t.Errorf("the scores of a capped run sum to %v", sum)
			}

			e := &oracle.Errors{Name: name}
			invalid := centrality.ErrInvalidInput
			if name == "extern" {
				invalid = extern.ErrInvalidInput
			}
			refuse := func(what string, o centrality.PageRankOptions) {
				e.Refused = append(e.Refused, oracle.Refusal{Name: what, Want: invalid, Run: func() error {
					_, err := run(context.Background(), o)
					return err
				}})
			}
			for v, x := range badUnit() {
				refuse("damping "+v, centrality.PageRankOptions{Damping: x})
			}
			for v, x := range badTolerance() {
				refuse("tolerance "+v, centrality.PageRankOptions{Tolerance: x})
			}
			if name != "PageRank" {
				e.Ctx = func(ctx context.Context) error { _, err := run(ctx, centrality.PageRankOptions{}); return err }
			}
			e.Check(t)
			if name == "PageRank" {
				return
			}
			// One poll per iteration.
			full, err := run(t.Context(), fixed(25))
			must(t, "fixed iterations", g, err)
			if full.Iters < 3 {
				t.Fatalf("only %d iterations", full.Iters)
			}
			oracle.CheckPolls(t, full.Iters/oracle.GranularityOf("pagerank").Steps, func(ctx context.Context) error {
				_, err := run(ctx, fixed(25))
				return err
			})
		})
	}
	t.Run("closed reader", func(t *testing.T) {
		path := filepath.Join(env.TempDir(), "closed.csr")
		if _, err := csrfile.WriteToFile(path, c); err != nil {
			t.Fatal(err)
		}
		r, err := csrfile.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		(&oracle.Errors{Name: "extern", Refused: []oracle.Refusal{{
			Name: "closed reader", Want: csrfile.ErrReaderClosed,
			Run: func() error { _, _, err := extern.PageRank(r, extern.PageRankOptions{}); return err },
		}}}).Check(t)
	})
}

// slotProbe is a context that records the largest number of budget slots held
// while a run polls it: the proof that a run took the parallel path.
type slotProbe struct {
	context.Context //nolint:containedctx // the type is itself a context, which embeds its parent
	budget          *centrality.PageRankBudget
	most            int
}

func (p *slotProbe) Err() error {
	p.most = max(p.most, p.budget.InUse())
	return p.Context.Err()
}

// TestPageRankParallel compares runs above the parallel threshold (2048 live
// nodes) under one and four processors and under every budget. Each iterate is
// documented as bit-identical, so runs of equal iteration count are too; only
// the stopping iteration may differ, by a step below the tolerance.
func TestPageRankParallel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const procs = 4
	sparse := oracle.Generate[float64](r, oracle.DomainSparse, oracle.Spec{N: 2600})
	cyclic := oracle.Generate[float64](r, oracle.DomainCyc, oracle.Spec{N: 2300, AvgDegree: 3})
	for name, c := range map[string]*csr.CSR[float64]{
		"dangling": sparse.CSR(t), "cyclic": cyclic.CSR(t), "symmetric": cyclic.CSR(t).BuildSymmetric(),
	} {
		t.Run(name, func(t *testing.T) {
			g := oracle.FromCSR(c)
			for _, o := range []centrality.PageRankOptions{fixed(20), {Damping: 0.85, MaxIterations: 1000, Tolerance: 1e-9}} {
				env.SetGOMAXPROCS(1)
				serial, err := pack(centrality.PageRank(c, o))
				must(t, "serial", name, err)
				if o.MaxIterations > 20 {
					must(t, "serial", name, oracle.CheckPageRank(g, o.Damping, o.Tolerance, serial.Score))
				}
				env.SetGOMAXPROCS(procs)
				ranker := centrality.NewPageRanker(c)
				for capacity := range 4 {
					o.Budget = nil
					ctx := &slotProbe{Context: context.Background()}
					if capacity > 0 {
						b, err := centrality.NewPageRankBudget(capacity)
						must(t, "budget", capacity, err)
						if b.Capacity() != capacity {
							t.Errorf("Capacity() = %d, want %d", b.Capacity(), capacity)
						}
						o.Budget, ctx.budget = b, b
					}
					run := func() (scored, error) {
						if ctx.budget == nil {
							return pack(centrality.PageRankCtx(context.Background(), c, o))
						}
						return pack(centrality.PageRankCtx(ctx, c, o))
					}
					got, err := run()
					must(t, "parallel", name, err)
					if got.Iters == serial.Iters {
						must(t, "parallel against serial", capacity, oracle.Identical(serial, got))
					} else {
						must(t, "parallel against serial", capacity, oracle.WithinL1(serial.Score, got.Score, o.Tolerance))
					}
					again, err := pack(ranker.Run(context.Background(), o))
					must(t, "PageRanker.Run", name, err)
					must(t, "PageRanker.Run against PageRankCtx", capacity, oracle.Identical(got, again))
					if capacity > 0 {
						// Fewer than two free slots fall back to one worker.
						want := capacity
						if capacity == 1 {
							want = 0
						}
						if ctx.most != want || o.Budget.InUse() != 0 {
							t.Errorf("budget of %d: %d slots held during the run, want %d; %d after it", capacity, ctx.most, want, o.Budget.InUse())
						}
					}
				}
				o.Budget = nil
			}
			b, err := centrality.NewPageRankBudget(3)
			must(t, "budget", 3, err)
			o := fixed(10)
			o.Budget = b
			want, err := pack(centrality.PageRank(c, fixed(10)))
			must(t, "reference run", name, err)
			concurrently(t, "PageRank under a shared budget", want, func() (scored, error) { return pack(centrality.PageRank(c, o)) })
			if b.InUse() != 0 {
				t.Errorf("%d slots held after concurrent runs", b.InUse())
			}
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			(&oracle.Errors{Name: "parallel", Ctx: func(ctx context.Context) error {
				_, _, err := centrality.PageRankCtx(ctx, c, o)
				return err
			}}).Check(t)
			if _, _, err := centrality.PageRankCtx(cancelled, c, o); err == nil || b.InUse() != 0 {
				t.Errorf("cancelled run: error %v, %d slots held", err, b.InUse())
			}
		})
	}
	for _, capacity := range []int{0, -1} {
		if _, err := centrality.NewPageRankBudget(capacity); err == nil {
			t.Errorf("a budget of %d slots is accepted", capacity)
		}
	}
	if runtime.GOMAXPROCS(0) != procs {
		t.Errorf("GOMAXPROCS is %d", runtime.GOMAXPROCS(0))
	}
}

// TestPageRanker checks the reusable form: Run equals the one-shot call, RunFrom
// converges to the same vector from any prior, and a refused prior changes
// nothing.
func TestPageRanker(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	warm := 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			g := draw(env, d, 5, 30)
			c := g.CSR(t)
			opts := centrality.PageRankOptions{Damping: testfw.Pick(r, []float64{0.6, 0.85}), MaxIterations: 10_000, Tolerance: 1e-10}
			tol := oracle.PageRankRestartTol(opts.Damping, opts.Tolerance) + rounding
			oneShot, err := pack(centrality.PageRankCtx(ctx, c, opts))
			must(t, "PageRankCtx", g, err)
			p := centrality.NewPageRanker(c)
			same := func(what string, got []float64, iters int, err error) {
				t.Helper()
				must(t, what, g, err)
				must(t, what, g, oracle.Identical(oneShot, scored{got, iters}))
			}
			for range 2 { // the second run starts from used buffers
				x, n, err := p.Run(ctx, opts)
				same("Run", x, n, err)
			}
			x, n, err := p.RunFrom(ctx, opts, nil)
			same("RunFrom without prior", x, n, err)
			x, n, err = p.RunFrom(ctx, opts, []float64{})
			same("RunFrom with an empty prior", x, n, err)
			x, n, err = p.RunFrom(ctx, opts, make([]float64, g.N))
			same("RunFrom with a prior without mass", x, n, err)
			if len(g.Arcs) == 0 {
				return
			}

			random := make([]float64, g.N+r.IntN(3))
			for i := range random {
				random[i] = r.Float64()
			}
			before, _, err := centrality.PageRankCtx(ctx, g.WithoutArc(r.IntN(len(g.Arcs))).CSR(t), opts)
			must(t, "earlier snapshot", g, err)
			own, _, err := p.Run(ctx, opts)
			must(t, "Run", g, err)
			for what, prior := range map[string][]float64{
				"random": random, "short": random[:1+r.IntN(g.N)], "earlier snapshot": before, "its own result": own,
			} {
				keep := slices.Clone(prior)
				got, _, err := p.RunFrom(ctx, opts, prior)
				must(t, "RunFrom from "+what, g, err)
				must(t, "RunFrom from "+what, g, oracle.CheckPageRank(g, opts.Damping, opts.Tolerance, got))
				must(t, "RunFrom from "+what, g, oracle.WithinL1(oneShot.Score, got, tol))
				if what != "its own result" {
					must(t, "the prior is only read", g, oracle.Identical(keep, prior))
				}
				warm++
			}

			held, _, err := p.Run(ctx, opts)
			must(t, "Run", g, err)
			at := g.Arcs[r.IntN(len(g.Arcs))].To
			for name, bad := range map[string]float64{"negative": -1e-3, "NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
				prior := slices.Clone(oneShot.Score)
				prior[at] = bad
				(&oracle.Errors{Name: "RunFrom", Refused: []oracle.Refusal{{
					Name: name + " prior", Want: centrality.ErrInvalidInput,
					Run: func() error { _, _, err := p.RunFrom(ctx, opts, prior); return err },
				}}}).Check(t)
				must(t, "state after a refused prior", g, oracle.Identical(oneShot.Score, held))
			}
			x, n, err = p.Run(ctx, opts)
			same("Run after refused priors", x, n, err)
		})
	}
	if warm < 60 {
		t.Errorf("only %d warm starts", warm)
	}
}

// TestPageRankGoldens compares PageRank with networkx.
func TestPageRankGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "pagerank")
	for _, f := range files {
		g := f.Graph(t)
		opts := centrality.PageRankOptions{Damping: f.Params.Float(t, "damping"), MaxIterations: 10_000, Tolerance: 1e-13}
		got, _, err := centrality.PageRank(g.CSR(t), opts)
		must(t, f.ID(), g, err)
		must(t, f.ID(), g, oracle.WithinL1(f.Values.Floats(t, "score"), got, oracle.PageRankStepBound(opts.Damping, opts.Tolerance)+rounding))
	}
	t.Logf("%d comparisons", len(files))
}

// TestPageRankGraphalytics compares PageRank, in memory and semi-external, with
// the reference output of the Graphalytics examples.
func TestPageRankGraphalytics(t *testing.T) {
	env := testfw.Begin(t)
	for _, name := range []string{"example-directed", "example-undirected"} {
		t.Run(name, func(t *testing.T) {
			datasets.Require(t, env, name)
			p, err := datasets.Params(name)
			must(t, "parameters", name, err)
			a, err := datasets.Arcs(t.Context(), env, name)
			must(t, "arcs", name, err)
			opts, err := datasets.PageRankOptions(&p, a)
			must(t, "options", name, err)
			c, err := a.CSR()
			must(t, "CSR", name, err)
			if !a.Directed {
				c = c.BuildSymmetric()
			}
			ref, err := datasets.Reference(name, datasets.AlgoPR)
			must(t, "reference", name, err)
			got, _, err := centrality.PageRankCtx(t.Context(), c, opts)
			must(t, "PageRankCtx", name, err)
			_, err = datasets.EpsilonMatch(got, ref.Floats)
			must(t, "PageRankCtx", name, err)
			got, _, err = extern.PageRank(mapped(t, env, c), extern.PageRankOptions{
				Damping: opts.Damping, MaxIterations: opts.MaxIterations, Tolerance: opts.Tolerance,
			})
			must(t, "extern.PageRank", name, err)
			_, err = datasets.EpsilonMatch(got, ref.Floats)
			must(t, "extern.PageRank", name, err)
		})
	}
}

// TestPageRankStore duels the store entry point with the CSR one.
func TestPageRankStore(t *testing.T) {
	env := testfw.Begin(t)
	opts := centrality.DefaultPageRankOptions()
	for _, d := range []oracle.Domain{oracle.DomainGhost, oracle.DomainPar} {
		t.Run(string(d), func(t *testing.T) {
			ls := oracle.LoadStore(t, env, draw(env, d, 8, 16))
			run := func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (scored, error) {
				return pack(centrality.PageRankStore(ctx, src, f, b, opts))
			}
			oracle.DuelStore(t, ls, search.ProjectOutgoing,
				func(ctx context.Context, c *csr.CSR[float64]) (scored, error) {
					return pack(centrality.PageRankCtx(ctx, c, opts))
				}, run)
			storeErrors(t, ls, "PageRankStore", false,
				func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, _ search.Projection, b *memtrack.Account) (scored, error) {
					return run(ctx, src, f, b)
				})
		})
	}
}

// leaky is PageRank that forgets the mass of dangling nodes, the defect the
// certificate must detect. (Rescaled to sum 1 it would be right: the uniform
// redistribution only multiplies the solution by a constant.)
func leaky(g *oracle.Graph[float64], d float64) []float64 {
	live, n := g.Live(), float64(g.LiveCount())
	x := make([]float64, g.N)
	for range 500 {
		next := make([]float64, g.N)
		for v, arcs := range g.Out() {
			if live[v] {
				next[v] += (1 - d) / n
			}
			for _, k := range arcs {
				next[g.Arcs[k].To] += d * x[v] / float64(len(arcs))
			}
		}
		x = next
	}
	return x
}

// TestDetectsLostDanglingMass proves the fixed-point certificate rejects a
// PageRank that drops the mass of dangling nodes, and accepts the production
// answer on the same graphs.
func TestDetectsLostDanglingMass(t *testing.T) {
	env := testfw.Begin(t)
	const d, tol = 0.85, 1e-9
	for range testfw.AtLeast(env.Rand(), 10) {
		// A strongly connected graph with one dangling node behind it.
		g := draw(env, oracle.DomainCyc, 4, 20)
		h := g.Append(1, 0).WithArcs(oracle.Arc[float64]{From: g.Arcs[0].From, To: graph.NodeID(g.N), W: 1})
		got, _, err := centrality.PageRank(h.CSR(t), centrality.PageRankOptions{Damping: d, MaxIterations: 10_000, Tolerance: tol})
		must(t, "PageRank", h, err)
		must(t, "PageRank", h, oracle.CheckPageRank(h, d, tol, got))
		bad := leaky(h, d)
		if oracle.CheckPageRank(h, d, tol, bad) == nil || oracle.PageRankResidual(h, d, bad) <= d*tol+rounding {
			t.Errorf("the certificate accepts a PageRank without dangling mass\n%s", h)
		}
	}
}
