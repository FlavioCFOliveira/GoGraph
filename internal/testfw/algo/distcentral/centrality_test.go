package distcentral

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

type (
	account = *memtrack.Account
	csrI    = *csr.CSR[int64]
	stored  = storecsr.Source[int64]
	filter  = storecsr.Filter
)

// measure is a distance centrality: its entry points, reference and tolerance.
type measure struct {
	name  string
	plain func(c csrI) []float64
	ctx   func(ctx context.Context, c csrI) ([]float64, error)
	store func(ctx context.Context, s stored, f filter, proj search.Projection, b account) ([]float64, error)
	ref   func(g *oracle.Graph[int64]) []float64
	// agree compares the scores of a graph of order n with the reference.
	agree func(want, got []float64, n int) error
	// nx is the relative tolerance against networkx, whose operations differ.
	nx func(n int) float64
}

func measures() []measure {
	return []measure{
		{
			"closeness", centrality.Closeness[int64], centrality.ClosenessCtx[int64], centrality.ClosenessStore[int64], oracle.Closeness[int64],
			func(want, got []float64, _ int) error { return oracle.Identical(want, got) },
			// Three roundings on each side: two quotients and a product.
			func(int) float64 { return 8 * oracle.U },
		},
		{
			"harmonic", centrality.Harmonic[int64], centrality.HarmonicCtx[int64], centrality.HarmonicStore[int64], oracle.Harmonic[int64],
			func(want, got []float64, n int) error { return oracle.WithinRel(want, got, oracle.HarmonicTol(n)) },
			oracle.HarmonicTol,
		},
	}
}

func TestCentrality(t *testing.T) {
	testfw.Begin(t)
	for _, m := range measures() {
		t.Run(m.name, func(t *testing.T) {
			testfw.Begin(t)
			eachGraph(t, oracle.Domains[int64](), 4, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
				return checkMeasure(t, env, m, g)
			})
		})
	}
}

func checkMeasure(t *testing.T, env *testfw.Env, m measure, g *oracle.Graph[int64]) int {
	t.Helper()
	r, c, n := env.Rand(), g.CSR(t), g.Order()
	base := m.plain(c)
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	check("reference", m.agree(m.ref(g), base, n))
	again, err := m.ctx(t.Context(), c)
	check("Ctx variant", errors.Join(err, oracle.Identical(base, again)))
	check("incoming distances on the reversed CSR", m.agree(m.ref(g.Reverse()), m.plain(c.BuildReverse()), n))
	check("undirected distances on the symmetric CSR", m.agree(m.ref(g.Symmetric()), m.plain(c.BuildSymmetric()), n))
	check("isolated nodes", checkRescale(m, g, testfw.IntBetween(r, 1, 5)))
	wide, at := g.Interleave(r, 0, testfw.IntBetween(r, 1, 5))
	check("ghost slots", moved(base, m.plain(wide.CSR(t)), at, m, n))
	perm := oracle.RandomPerm(r, g.N)
	check("relabelling", moved(base, m.plain(g.Relabel(perm).CSR(t)), perm, m, n))
	check("parallel arcs", m.agree(base, m.plain(g.Duplicate(2).CSR(t)), n))
	return 8
}

// moved requires score got[at[v]] to equal base[v], and every other score to be
// 0.
func moved(base, got []float64, at []graph.NodeID, m measure, n int) error {
	want := make([]float64, len(got))
	for v, id := range at {
		want[id] = base[v]
	}
	return m.agree(want, got, n)
}

// checkRescale requires k more isolated nodes to scale every score by
// (n−1)/(n+k−1), n being the order. Both sides are multiplied out. The scores
// share r/Σd, respectively the sum of reciprocals; what remains is at most
// three roundings on each side.
func checkRescale(m measure, g *oracle.Graph[int64], k int) error {
	small, err := g.Build()
	if err != nil {
		return err
	}
	large, err := g.Append(k, 0).Build()
	if err != nil {
		return err
	}
	before, after := m.plain(small), m.plain(large)
	for v := range before {
		before[v] *= float64(g.Order() - 1)
		after[v] *= float64(g.Order() + k - 1)
	}
	for v := len(before); v < len(after); v++ {
		if after[v] != 0 {
			return fmt.Errorf("isolated node %d scores %v", v, after[v])
		}
	}
	return oracle.WithinRel(before, after[:len(before)], 8*oracle.U)
}

// TestDetectors feeds the isolated-node relation measures normalised by the live
// count instead of the order.
func TestDetectors(t *testing.T) {
	env := testfw.Begin(t)
	g := oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 12})
	for _, m := range measures() {
		if err := checkRescale(m, g, 3); err != nil {
			t.Errorf("%s: a correct measure is rejected: %v", m.name, err)
		}
		correct := m.plain
		m.plain = func(c csrI) []float64 {
			live := 0
			for _, l := range c.LiveMask() {
				if l {
					live++
				}
			}
			out := correct(c)
			for v := range out {
				out[v] *= float64(c.Order()-1) / float64(live-1)
			}
			return out
		}
		if checkRescale(m, g, 3) == nil {
			t.Errorf("%s: a measure normalised by the live count is accepted", m.name)
		}
	}
	d := oracle.Diameter(g)
	for _, wrong := range []outcome{{d - 1, d - 1, true}, {d, d + 1, true}, {d + 1, d + 1, true}, {d, d, false}} {
		if judgeDiameter(d, wrong) == nil {
			t.Errorf("diameter %d: the answer %+v is accepted", d, wrong)
		}
	}
}

func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	for _, m := range measures() {
		files := golden.LoadFamily(t, m.name)
		for _, f := range files {
			t.Run(f.ID(), func(t *testing.T) {
				testfw.Begin(t)
				g := oracle.Convert[int64](f.Graph(t)) // weights do not matter
				if err := oracle.WithinRel(f.Values.Floats(t, "score"), m.plain(g.CSR(t)), m.nx(g.Order())); err != nil {
					t.Error(err)
				}
			})
		}
		t.Logf("%s: %d goldens compared", m.name, len(files))
	}
	files := golden.LoadFamily(t, "diameter")
	for _, f := range files {
		t.Run(f.ID(), func(t *testing.T) {
			testfw.Begin(t)
			if err := judgeDiameter(f.Values.Int(t, "diameter"), diameter(f.Graph(t).CSR(t).BuildSymmetric())); err != nil {
				t.Error(err)
			}
		})
	}
	t.Logf("diameter: %d goldens compared", len(files))
}

// TestStores duels every ...Store entry point with the CSR entry point on the
// projection it documents.
func TestStores(t *testing.T) {
	testfw.Begin(t)
	for _, d := range []oracle.Domain{
		oracle.DomainGhost, oracle.DomainIso, oracle.DomainLoop, oracle.DomainRecip, oracle.DomainPar, oracle.DomainDisc, oracle.DomainSingle,
	} {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			ls := oracle.LoadStore(t, env, oracle.Generate[int64](env.Rand(), d, oracle.Spec{N: 18}))
			for _, m := range measures() {
				for _, proj := range []search.Projection{search.ProjectOutgoing, search.ProjectIncoming, search.ProjectUndirected} {
					t.Run(m.name+"/"+proj.String(), func(t *testing.T) {
						oracle.DuelStore(t, ls, proj, m.ctx, func(ctx context.Context, s stored, f filter, b account) ([]float64, error) {
							return m.store(ctx, s, f, proj, b)
						})
					})
				}
			}
			t.Run("diameter", func(t *testing.T) {
				oracle.DuelStore(t, ls, search.ProjectUndirected,
					func(ctx context.Context, c csrI) (outcome, error) { return wrap(search.DiameterCtx(ctx, c)) },
					func(ctx context.Context, s stored, f filter, b account) (outcome, error) {
						return wrap(search.DiameterStore(ctx, s, f, b))
					})
			})
		})
	}
}

func TestErrors(t *testing.T) {
	env := testfw.Begin(t)
	ls := oracle.LoadStore(t, env, oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 12}))
	type run = func(ctx context.Context, s stored, proj search.Projection, b account) error
	rows := map[string]run{"DiameterStore": func(ctx context.Context, s stored, _ search.Projection, b account) error {
		_, err := wrap(search.DiameterStore(ctx, s, filter{}, b))
		return err
	}}
	for _, m := range measures() {
		rows[m.name+" store"] = func(ctx context.Context, s stored, proj search.Projection, b account) error {
			_, err := m.store(ctx, s, filter{}, proj, b)
			return err
		}
	}
	for name, call := range rows {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			contract := &oracle.Errors{
				Name: name,
				Ctx: func(ctx context.Context) error {
					return call(ctx, ls.CSRSource(nil), search.ProjectOutgoing, oracle.NewAccount(t, 0))
				},
				Budget: func(ctx context.Context, b account) error {
					return call(ctx, ls.CSRSource(nil), search.ProjectOutgoing, b)
				},
				Projection: func(ctx context.Context, proj search.Projection) error {
					return call(ctx, ls.CSRSource(nil), proj, oracle.NewAccount(t, 0))
				},
				Revoked: func(ctx context.Context) error {
					return call(ctx, ls.CSRSource(func() bool { return true }), search.ProjectOutgoing, oracle.NewAccount(t, 0))
				},
			}
			if name == "DiameterStore" {
				contract.Projection = nil // it takes none
			}
			contract.Check(t)
		})
	}
	// Disjoint arcs keep each of the 3000 searches trivial.
	pairs := &oracle.Graph[int64]{N: 3000}
	for v := 0; v < pairs.N; v += 2 {
		pairs.Arcs = append(pairs.Arcs, oracle.Arc[int64]{From: graph.NodeID(v), To: graph.NodeID(v + 1)})
	}
	c := pairs.CSR(t)
	for _, m := range measures() {
		t.Run(m.name+" polls", func(t *testing.T) {
			testfw.Begin(t)
			oracle.CheckPolls(t, 1+(pairs.N-1)/oracle.GranularityOf(m.name).Steps, func(ctx context.Context) error {
				_, err := m.ctx(ctx, c)
				return err
			})
		})
	}
}
