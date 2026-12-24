package spectral_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// dense returns a rank map as a vector over [0, n).
func dense(n int, ranks map[graph.NodeID]float64) []float64 {
	out := make([]float64, n)
	for id, x := range ranks {
		out[id] = x
	}
	return out
}

// TestPushReference judges the push algorithm by the push invariant against the
// direct solution of the personalised system, on every domain and from every
// kind of source, isolated ids and ghost slots included.
func TestPushReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, unreachable, dangling, deficient := 0, 0, 0, 0
	for _, d := range oracle.Domains[float64](oracle.DomainEmpty) {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 6) {
				g := draw(env, d, 4, 30)
				src := testfw.Pick(r, []graph.NodeID{g.Source, graph.NodeID(r.IntN(g.N))})
				opts := centrality.PPRPushOptions{
					Damping: testfw.Pick(r, []float64{0.85, 0.5}), Epsilon: testfw.Pick(r, []float64{1e-2, 1e-4, 1e-8}),
				}
				exact, err := oracle.PersonalisedPageRank(g, opts.Damping, src)
				must(t, "reference", g, err)
				check := func(what string, h *oracle.Graph[float64], src graph.NodeID, exact []float64) []float64 {
					t.Helper()
					got, err := centrality.PersonalisedPushPageRank(h.CSR(t), src, opts)
					must(t, what, h, err)
					must(t, what, h, oracle.CheckPush(h, src, opts.Epsilon, got, exact))
					compared++
					return got
				}
				base := check(string(d), g, src, exact)
				var sum float64
				for _, x := range base {
					sum += x
				}
				if 1-sum > 1e-9 {
					deficient++
				}

				perm := oracle.RandomPerm(r, g.N)
				check("relabelled", g.Relabel(perm), perm[src], moved(exact, g.N, perm))
				padded, place := g.Interleave(r, 2, 2)
				check("padded", padded, place[src], moved(exact, padded.N, place))
				check("duplicated arcs", g.Duplicate(2), src, exact)

				// Arcs that leave unreachable ids change nothing at all.
				var outside []graph.NodeID
				for v, h := range oracle.Hops(g, src) {
					if h < 0 {
						outside = append(outside, graph.NodeID(v))
					} else if len(g.Out()[v]) == 0 {
						dangling++
					}
				}
				if len(outside) == 0 {
					continue
				}
				extra := make([]oracle.Arc[float64], 5)
				for i := range extra {
					extra[i] = oracle.Arc[float64]{From: testfw.Pick(r, outside), To: graph.NodeID(r.IntN(g.N)), W: 1}
				}
				same, err := centrality.PersonalisedPushPageRank(g.WithArcs(extra...).CSR(t), src, opts)
				must(t, "arcs from unreachable ids", g, err)
				must(t, "arcs from unreachable ids", g, oracle.Identical(base, same))
				unreachable++
			}
		})
	}
	t.Logf("%d comparisons, %d with unreachable ids, %d dangling ids reached, %d with residue left", compared, unreachable, dangling, deficient)
	if compared < 400 || unreachable < 30 || dangling < 30 || deficient < 30 {
		t.Errorf("%d comparisons, %d with unreachable ids, %d dangling ids reached, %d with residue left: too few",
			compared, unreachable, dangling, deficient)
	}
}

// TestPushSources duels the CSR form with its context form and with the source
// form over a CSR and over a store cursor, whose arc order differs: the push
// then runs in another order and its answer is judged by the invariant.
func TestPushSources(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	dangling := 0
	for _, d := range []oracle.Domain{oracle.DomainGhost, oracle.DomainPar, oracle.DomainDisc} {
		t.Run(string(d), func(t *testing.T) {
			// One more node without out-arcs, so that each graph has a dangling
			// node some source reaches.
			drawn := draw(env, d, 8, 20)
			drawn = drawn.Append(1, 0).WithArcs(oracle.Arc[float64]{From: drawn.Arcs[0].From, To: graph.NodeID(drawn.N), W: 1})
			ls := oracle.LoadStore(t, env, drawn)
			g := ls.Graph
			c := g.CSR(t)
			opts := centrality.PPRPushOptions{Epsilon: 1e-5}
			form := func(src graph.NodeID) oracle.Variant[[]float64] {
				return oracle.Variant[[]float64]{Name: "PersonalisedPushPageRank", Run: func(context.Context) ([]float64, error) {
					return centrality.PersonalisedPushPageRank(c, src, opts)
				}}
			}
			var visible []graph.NodeID // the source form knows visible nodes only
			for v := range g.N {
				if !g.Ghost[v] {
					visible = append(visible, graph.NodeID(v))
				}
			}
			sources := ls.Sources(t)
			for _, src := range visible {
				exact, err := oracle.PersonalisedPageRank(g, 0.85, src)
				must(t, "reference", g, err)
				for v, out := range g.Out() {
					if len(out) == 0 && v != int(src) && exact[v] > 0 {
						dangling++
					}
				}
				oracle.Duel(t, form(src), oracle.Variant[[]float64]{Name: "ctx", Run: func(ctx context.Context) ([]float64, error) {
					return centrality.PersonalisedPushPageRankCtx(ctx, c, src, opts)
				}})
				oracle.DuelSources(t, sources, form(src),
					func(ctx context.Context, s search.AdjacencySource[float64], b *memtrack.Account) ([]float64, error) {
						ranks, err := centrality.PersonalisedPushPageRankSource(ctx, s, src, opts, b)
						return dense(g.N, ranks), err
					},
					nil, func(_, got []float64) error { return oracle.CheckPush(g, src, opts.Epsilon, got, exact) })
			}

			src := testfw.Pick(r, visible)
			base := form(src)
			concurrently(t, "push", mustPush(t, base), func() ([]float64, error) { return base.Run(context.Background()) })
			(&oracle.Errors{
				Name: "source form",
				Ctx: func(ctx context.Context) error {
					_, err := centrality.PersonalisedPushPageRankSource(ctx, ls.CursorSource(t).Source, src, opts, oracle.NewAccount(t, 0))
					return err
				},
				Budget: func(ctx context.Context, b *memtrack.Account) error {
					_, err := centrality.PersonalisedPushPageRankSource(ctx, g.CSRSource(t).Source, src, opts, b)
					return err
				},
				Revoked: func(ctx context.Context) error {
					cfg := ls.CSRSource(nil)
					s, err := search.NewCursorSource(search.CursorConfig[float64]{
						Kernel: cfg.Kernel, Snapshot: cfg.Snapshot, Decode: cfg.Decode, Revoked: func() bool { return true },
					})
					if err != nil {
						return err
					}
					defer s.Close()
					_, err = centrality.PersonalisedPushPageRankSource(ctx, s, src, opts, oracle.NewAccount(t, 0))
					return err
				},
			}).Check(t)

			for name, absent := range map[string]graph.NodeID{"id space end": graph.NodeID(g.N), "far": 1 << 40} {
				if out, err := centrality.PersonalisedPushPageRank(c, absent, opts); out != nil || err != nil {
					t.Errorf("source beyond the ids (%s): %v, %v; want nil, nil", name, out, err)
				}
				for _, s := range ls.Sources(t) {
					out, err := centrality.PersonalisedPushPageRankSource(t.Context(), s.Source, absent, opts, oracle.NewAccount(t, 0))
					if out != nil || err != nil {
						t.Errorf("%s: absent source (%s): %v, %v; want nil, nil", s.Name, name, out, err)
					}
				}
			}
		})
	}
	if dangling < 3 {
		t.Errorf("only %d dangling ids reached", dangling)
	}
	if out, err := centrality.PersonalisedPushPageRank((&oracle.Graph[float64]{}).CSR(t), 0, centrality.PPRPushOptions{}); out != nil || err != nil {
		t.Errorf("empty graph: %v, %v; want nil, nil", out, err)
	}
}

func mustPush(t *testing.T, v oracle.Variant[[]float64]) []float64 {
	t.Helper()
	out, err := v.Run(context.Background())
	must(t, v.Name, "", err)
	return out
}

// TestPushErrors checks the step budget, the refused options and the
// cancellation granularity of 4096 pushes.
func TestPushErrors(t *testing.T) {
	env := testfw.Begin(t)
	g := oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 100, AvgDegree: 2})
	c := g.CSR(t)
	source := func(ctx context.Context, s search.AdjacencySource[float64], o centrality.PPRPushOptions) ([]float64, error) {
		ranks, err := centrality.PersonalisedPushPageRankSource(ctx, s, g.Source, o, oracle.NewAccount(t, 0))
		return dense(g.N, ranks), err
	}
	csrForm := func(ctx context.Context, o centrality.PPRPushOptions) ([]float64, error) {
		return centrality.PersonalisedPushPageRankCtx(ctx, c, g.Source, o)
	}
	exact, err := oracle.PersonalisedPageRank(g, 0.85, g.Source)
	must(t, "reference", g, err)

	const steps = 4096
	fine := centrality.PPRPushOptions{Epsilon: 1e-12}
	capped := fine
	capped.MaxSteps = 2 * steps
	for name, run := range map[string]func(ctx context.Context, o centrality.PPRPushOptions) ([]float64, error){
		"CSR": csrForm,
		"source": func(ctx context.Context, o centrality.PPRPushOptions) ([]float64, error) {
			return source(ctx, g.CSRSource(t).Source, o)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, o := range []centrality.PPRPushOptions{capped, {Epsilon: 1e-12, MaxSteps: 1}} {
				partial, err := run(t.Context(), o)
				if !errors.Is(err, centrality.ErrMaxStepsExceeded) {
					t.Fatalf("a budget of %d steps: error %v, want ErrMaxStepsExceeded", o.MaxSteps, err)
				}
				var sum float64
				for v, x := range partial {
					if x < 0 || x > exact[v]+rounding {
						t.Errorf("partial score %v of id %d outside [0, %v]", x, v, exact[v])
					}
					sum += x
				}
				if sum <= 0 {
					t.Errorf("a budget of %d steps returns no partial vector", o.MaxSteps)
				}
			}
			def, err := run(t.Context(), centrality.PPRPushOptions{})
			must(t, "zero options", g, err)
			explicit, err := run(t.Context(), centrality.DefaultPPRPushOptions())
			must(t, "default options", g, err)
			must(t, "zero options are the defaults", g, oracle.Identical(explicit, def))

			e := &oracle.Errors{Name: name, Ctx: func(ctx context.Context) error {
				_, err := run(ctx, centrality.PPRPushOptions{})
				return err
			}}
			refuse := func(what string, o centrality.PPRPushOptions) {
				e.Refused = append(e.Refused, oracle.Refusal{Name: what, Want: centrality.ErrInvalidInput, Run: func() error {
					_, err := run(context.Background(), o)
					return err
				}})
			}
			for v, x := range badUnit() {
				refuse("damping "+v, centrality.PPRPushOptions{Damping: x})
			}
			for v, x := range badTolerance() {
				refuse("epsilon "+v, centrality.PPRPushOptions{Epsilon: x})
			}
			e.Check(t)
			// The capped run above proves more than 2·4096 pushes, so polls
			// at pushes 0, 4096 and 8192.
			oracle.CheckPolls(t, 3, func(ctx context.Context) error { _, err := run(ctx, fine); return err })
		})
	}
	// After a cancellation: at most 4096 pushes, one iteration each, and one
	// first degree read per id.
	bound := oracle.GranularityOf("ppr-push").Bound(1) + g.N
	oracle.CheckSourceCancel(t, func() search.AdjacencySource[float64] { return g.CSRSource(t).Source }, 100, bound,
		func(ctx context.Context, s search.AdjacencySource[float64]) error {
			_, err := source(ctx, s, fine)
			return err
		})
}

// TestPushGoldens judges the push algorithm by the invariant against networkx's
// personalised PageRank.
func TestPushGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "ppr")
	for _, f := range files {
		g := f.Graph(t)
		opts := centrality.PPRPushOptions{Damping: f.Params.Float(t, "damping"), Epsilon: 1e-9}
		got, err := centrality.PersonalisedPushPageRank(g.CSR(t), g.Source, opts)
		must(t, f.ID(), g, err)
		must(t, f.ID(), g, oracle.CheckPush(g, g.Source, opts.Epsilon, got, f.Values.Floats(t, "score")))
	}
	t.Logf("%d comparisons", len(files))
}
