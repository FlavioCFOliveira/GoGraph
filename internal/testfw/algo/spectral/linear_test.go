package spectral_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// sameIteration requires two runs of iters steps of x ← (I+Aᵀ)x/‖·‖ to agree
// component by component. Every operand is non-negative, so a step adds at most
// maxIn+n+8 roundings of relative size u to a component, in each run, and
// amplifies none (Higham §3.1). The absolute 1e-300 covers subnormal components.
func sameIteration(g *oracle.Graph[float64], iters int, want, got []float64) error {
	if len(want) != len(got) {
		return fmt.Errorf("%d scores, want %d", len(got), len(want))
	}
	rel := 2 * float64(iters+1) * float64(oracle.MaxInDegree(g)+g.N+8) * oracle.U
	for i := range want {
		if !(math.Abs(want[i]-got[i]) <= rel*want[i]+1e-300) {
			return fmt.Errorf("id %d scores %v, want %v within %g", i, got[i], want[i], rel*want[i])
		}
	}
	return nil
}

// TestEigenvectorReference judges eigenvector centrality on every domain by the
// residual its stopping rule implies and against an independent power iteration
// of the same length from the same start, which also covers reducible graphs,
// whose limit depends on the start.
func TestEigenvectorReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	converged, compared := map[oracle.Domain]int{}, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 5) {
				g := draw(env, d, 4, 30)
				opts := centrality.EigenvectorOptions{MaxIterations: 3000, Tolerance: testfw.Pick(r, []float64{1e-6, 1e-9})}
				check := func(what string, h *oracle.Graph[float64], ref *oracle.Graph[float64], place func([]float64) []float64) {
					t.Helper()
					got, iters, err := centrality.Eigenvector(h.CSR(t), opts)
					if errors.Is(err, centrality.ErrMaxStepsExceeded) {
						if got != nil || iters != opts.MaxIterations {
							t.Fatalf("%s: %d iterations and %v with the error %v\n%s", what, iters, got, err, h)
						}
						return // an acyclic graph has no dominant eigenvector to reach
					}
					must(t, what, h, err)
					step := float64(h.Order()) * opts.Tolerance
					norm := 1 + math.Sqrt(float64(oracle.MaxInDegree(h))*float64(maxOutDegree(h)))
					must(t, what, h, oracle.CheckEigenvector(h, norm*step+rounding, got))
					must(t, what, h, sameIteration(h, iters, place(oracle.PowerEigenvector(ref, iters)), got))
					converged[d]++
					compared++
				}
				same := func(x []float64) []float64 { return x }
				check(string(d), g, g, same)
				perm := oracle.RandomPerm(r, g.N)
				check("relabelled", g.Relabel(perm), g, func(x []float64) []float64 { return moved(x, g.N, perm) })
				padded, place := g.Interleave(r, 1, 2)
				check("padded", padded, g, func(x []float64) []float64 { return moved(x, padded.N, place) })
				check("symmetric", g.Symmetric(), g.Symmetric(), same)
				check("two copies", g.Union(g), g, func(x []float64) []float64 { // each copy holds half of the squared norm
					out := make([]float64, 0, 2*len(x))
					for range 2 {
						for _, v := range x {
							out = append(out, v/math.Sqrt2)
						}
					}
					return out
				})
			}
			if converged[d] == 0 {
				t.Errorf("no run converged")
			}
		})
	}
	t.Logf("%d comparisons", compared)
}

// TestEigenvectorPerron compares eigenvector centrality on connected symmetric
// graphs, bipartite ones included, with the dominant eigenvector of a Jacobi
// decomposition, for every arc multiplicity k: kA has the eigenvectors of A.
func TestEigenvectorPerron(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, bipartite := 0, 0
	for _, d := range oracle.Domains[float64]() {
		for range testfw.AtLeast(r, 5) {
			g := draw(env, d, 4, 25)
			perron, gap := oracle.Perron(g)
			if gap < 1e-2 || math.IsInf(gap, 1) {
				continue // no unique dominant direction, or a single live id
			}
			for _, k := range []int{1, 3} {
				h := g.Duplicate(k)
				got, _, err := centrality.Eigenvector(h.CSR(t).BuildSymmetric(), centrality.EigenvectorOptions{MaxIterations: 100_000, Tolerance: 1e-11})
				must(t, "Eigenvector", h, err)
				_, residual := oracle.Rayleigh(h.Symmetric(), got)
				separation := float64(k) * gap / 2 // the Rayleigh quotient is within residual of the largest eigenvalue
				if residual > separation {
					t.Fatalf("residual %g exceeds half the spectral gap %g\n%s", residual, separation, h)
				}
				// ‖x−v‖ = 2·sin(θ/2) ≤ √2·sin θ for unit vectors at θ ≤ π/2.
				must(t, "Eigenvector", h, oracle.WithinAbs(perron, got, math.Sqrt2*oracle.DavisKahanBound(residual, separation)+rounding))
				compared++
			}
			if d == oracle.DomainBip || d == oracle.DomainSparse {
				bipartite++
			}
		}
	}
	t.Logf("%d comparisons, %d graphs bipartite by construction", compared, bipartite)
	if compared < 60 || bipartite < 2 {
		t.Errorf("%d comparisons, %d graphs bipartite by construction: too few", compared, bipartite)
	}
}

// TestKatzReference compares Katz centrality with the direct solution of its
// linear system on every domain, for the automatic and an explicit attenuation.
func TestKatzReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared := 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 5) {
				g := draw(env, d, 4, 40)
				maxIn := oracle.MaxInDegree(g)
				opts := centrality.KatzOptions{
					Beta: testfw.Pick(r, []float64{0, 1, 0.25, 3}), MaxIterations: 10_000, Tolerance: testfw.Pick(r, []float64{1e-6, 1e-11}),
				}
				alpha := oracle.KatzAlpha(g)
				if r.IntN(2) == 0 {
					alpha = 0.6 / float64(1+maxIn)
					opts.Alpha = alpha
				}
				beta := opts.Beta
				if beta == 0 {
					beta = 1
				}
				exact := make([]float64, g.N)
				if len(g.Arcs) > 0 {
					var err error
					exact, err = oracle.Katz(g, alpha, beta)
					must(t, "reference", g, err)
				}
				check := func(what string, h *oracle.Graph[float64], alpha float64, want []float64) []float64 {
					t.Helper()
					o := opts
					if o.Alpha > 0 {
						o.Alpha = alpha
					}
					got, _, err := centrality.Katz(h.CSR(t), o)
					must(t, what, h, err)
					in := oracle.MaxInDegree(h)
					residual := alpha * float64(in) * float64(h.Order()) * o.Tolerance
					must(t, what, h, oracle.WithinAbs(want, got, 2*oracle.KatzBound(residual, alpha, in)/beta+rounding))
					must(t, what, h, oracle.CheckKatz(h, alpha, 2*residual/beta+rounding, got))
					compared++
					return got
				}
				got := check(string(d), g, alpha, exact)
				if opts.Alpha == 0 && len(g.Arcs) > 0 {
					// α·maxIn < 1 and ρ(A) ≤ maxIn: the automatic value converges.
					if !(alpha*float64(maxIn) < 1) {
						t.Fatalf("automatic attenuation %v with in-degree %d", alpha, maxIn)
					}
					o := opts
					o.Alpha = alpha
					explicit, _, err := centrality.Katz(g.CSR(t), o)
					must(t, "explicit automatic attenuation", g, err)
					must(t, "explicit automatic attenuation", g, oracle.Identical(got, explicit))
				}
				perm := oracle.RandomPerm(r, g.N)
				check("relabelled", g.Relabel(perm), alpha, moved(exact, g.N, perm))
				padded, place := g.Interleave(r, 1, 2)
				check("padded", padded, alpha, moved(exact, padded.N, place))
				if opts.Alpha > 0 {
					k := testfw.IntBetween(r, 2, 4)
					check("duplicated arcs, divided attenuation", g.Duplicate(k), alpha/float64(k), exact)
				}
			}
		})
	}
	t.Logf("%d comparisons", compared)
	if compared < 300 {
		t.Errorf("only %d comparisons", compared)
	}
}

// TestLinearGoldens compares eigenvector and Katz centrality with networkx.
func TestLinearGoldens(t *testing.T) {
	testfw.Begin(t)
	compared := 0
	for _, f := range golden.LoadFamily(t, "eigenvector") {
		g := f.Graph(t)
		got, _, err := centrality.Eigenvector(g.CSR(t), centrality.EigenvectorOptions{MaxIterations: 100_000, Tolerance: 1e-14})
		must(t, f.ID(), g, err)
		must(t, f.ID(), g, oracle.WithinAbs(f.Values.Floats(t, "score"), got, 1e-9))
		compared++
	}
	for _, f := range golden.LoadFamily(t, "katz") {
		g := f.Graph(t)
		alpha := f.Params.Float(t, "alpha")
		for _, a := range []float64{0, alpha} { // the golden's attenuation is the automatic one
			o := centrality.KatzOptions{Alpha: a, MaxIterations: 10_000, Tolerance: 1e-13}
			got, _, err := centrality.Katz(g.CSR(t), o)
			must(t, f.ID(), g, err)
			in := oracle.MaxInDegree(g)
			bound := oracle.KatzBound(alpha*float64(in)*float64(g.Order())*o.Tolerance, alpha, in)
			must(t, f.ID(), g, oracle.WithinAbs(f.Values.Floats(t, "score"), got, 2*bound+rounding))
			compared++
		}
	}
	t.Logf("%d comparisons", compared)
}

// iterative is eigenvector or Katz centrality with its variants.
type iterative struct {
	name  string
	plain func(c *csr.CSR[float64], iterations int, tol float64) (scored, error)
	ctx   func(ctx context.Context, c *csr.CSR[float64], iterations int, tol float64) (scored, error)
	store storeRun
}

func iteratives() []iterative {
	eigen := func(iterations int, tol float64) centrality.EigenvectorOptions {
		return centrality.EigenvectorOptions{MaxIterations: iterations, Tolerance: tol}
	}
	katz := func(iterations int, tol float64) centrality.KatzOptions {
		return centrality.KatzOptions{Beta: 1, MaxIterations: iterations, Tolerance: tol}
	}
	return []iterative{
		{
			"eigenvector",
			func(c *csr.CSR[float64], n int, tol float64) (scored, error) {
				return pack(centrality.Eigenvector(c, eigen(n, tol)))
			},
			func(ctx context.Context, c *csr.CSR[float64], n int, tol float64) (scored, error) {
				return pack(centrality.EigenvectorCtx(ctx, c, eigen(n, tol)))
			},
			func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection, b *memtrack.Account) (scored, error) {
				return pack(centrality.EigenvectorStore(ctx, src, f, p, b, eigen(storeIterations, storeTol)))
			},
		},
		{
			"katz",
			func(c *csr.CSR[float64], n int, tol float64) (scored, error) {
				return pack(centrality.Katz(c, katz(n, tol)))
			},
			func(ctx context.Context, c *csr.CSR[float64], n int, tol float64) (scored, error) {
				return pack(centrality.KatzCtx(ctx, c, katz(n, tol)))
			},
			func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection, b *memtrack.Account) (scored, error) {
				return pack(centrality.KatzStore(ctx, src, f, p, b, katz(storeIterations, storeTol)))
			},
		},
	}
}

// The options of the store duels.
const (
	storeIterations = 5000
	storeTol        = 1e-6
)

// TestLinearVariants duels the forms of eigenvector and Katz centrality and
// checks their error contract.
func TestLinearVariants(t *testing.T) {
	env := testfw.Begin(t)
	g := draw(env, oracle.DomainCyc, 20, 30)
	c := g.CSR(t)
	par := oracle.LoadStore(t, env, draw(env, oracle.DomainPar, 8, 14).WithArcs(oracle.Arc[float64]{From: 0, To: 1, W: 1}, oracle.Arc[float64]{From: 1, To: 0, W: 1}))
	ghost := oracle.LoadStore(t, env, draw(env, oracle.DomainGhost, 8, 14))
	for _, a := range iteratives() {
		t.Run(a.name, func(t *testing.T) {
			plain := func(context.Context) (scored, error) { return a.plain(c, 1000, 1e-8) }
			oracle.Duel(t, oracle.Variant[scored]{Name: a.name, Run: plain},
				oracle.Variant[scored]{Name: "ctx", Run: func(ctx context.Context) (scored, error) { return a.ctx(ctx, c, 1000, 1e-8) }})
			want, err := plain(t.Context())
			must(t, a.name, g, err)
			concurrently(t, a.name, want, func() (scored, error) { return plain(context.Background()) })

			for _, ls := range []*oracle.LoadedStore[float64]{par, ghost} {
				for _, proj := range []search.Projection{search.ProjectOutgoing, search.ProjectIncoming, search.ProjectUndirected} {
					oracle.DuelStore(t, ls, proj,
						func(ctx context.Context, c *csr.CSR[float64]) (scored, error) {
							out, err := a.ctx(ctx, c, storeIterations, storeTol)
							if err != nil && proj == search.ProjectUndirected { // a directed one may be acyclic
								t.Errorf("%s projection: %v", proj, err)
							}
							return out, err
						},
						func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (scored, error) {
							return a.store(ctx, src, f, proj, b)
						})
				}
			}
			storeErrors(t, par, a.name+" store", true, a.store)

			e := &oracle.Errors{Name: a.name, Ctx: func(ctx context.Context) error { _, err := a.ctx(ctx, c, 1000, 1e-8); return err }}
			refuse := func(what string, want error, iterations int, tol float64) {
				e.Refused = append(e.Refused, oracle.Refusal{Name: what, Want: want, Run: func() error {
					out, err := a.plain(c, iterations, tol)
					if out.Score != nil {
						t.Errorf("%s: %s: scores returned with the error %v", a.name, what, err)
					}
					return err
				}})
			}
			for v, x := range badTolerance() {
				refuse("tolerance "+v, centrality.ErrInvalidInput, 100, x)
			}
			refuse("tolerance 0", centrality.ErrInvalidInput, 100, 0)
			refuse("no iterations", centrality.ErrInvalidInput, 0, 1e-6)
			refuse("negative iterations", centrality.ErrInvalidInput, -1, 1e-6)
			refuse("too few iterations", centrality.ErrMaxStepsExceeded, 2, 1e-14)
			e.Check(t)

			if want.Iters < 3 {
				t.Fatalf("only %d iterations", want.Iters)
			}
			oracle.CheckPolls(t, want.Iters/oracle.GranularityOf(a.name).Steps, func(ctx context.Context) error {
				_, err := a.ctx(ctx, c, 1000, 1e-8)
				return err
			})
		})
	}
	t.Run("katz options", func(t *testing.T) {
		e := &oracle.Errors{Name: "katz"}
		for name, x := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
			for field, o := range map[string]centrality.KatzOptions{
				"alpha": {Alpha: x, MaxIterations: 10, Tolerance: 1e-6}, "beta": {Beta: x, MaxIterations: 10, Tolerance: 1e-6},
			} {
				e.Refused = append(e.Refused, oracle.Refusal{Name: field + " " + name, Want: centrality.ErrInvalidInput, Run: func() error {
					_, _, err := centrality.Katz(c, o)
					return err
				}})
			}
		}
		// A strongly connected graph has ρ(A) ≥ 1, so α = 2 diverges.
		e.Refused = append(e.Refused, oracle.Refusal{Name: "divergent alpha", Want: centrality.ErrMaxStepsExceeded, Run: func() error {
			_, _, err := centrality.Katz(c, centrality.KatzOptions{Alpha: 2, MaxIterations: 5000, Tolerance: 1e-6})
			return err
		}})
		e.Check(t)
	})
	if o := centrality.DefaultEigenvectorOptions(); o != (centrality.EigenvectorOptions{MaxIterations: 100, Tolerance: 1e-6}) {
		t.Errorf("eigenvector defaults %+v", o)
	}
	if o := centrality.DefaultKatzOptions(); o != (centrality.KatzOptions{Beta: 1, MaxIterations: 1000, Tolerance: 1e-6}) {
		t.Errorf("Katz defaults %+v", o)
	}
}
