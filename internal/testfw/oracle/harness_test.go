package oracle_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// sssp is a comparable single-source result.
type sssp struct {
	Dist   []float64
	Parent []graph.NodeID
	Found  []bool
}

func dijkstraInto(c *csr.CSR[float64], src graph.NodeID) func([]float64, []graph.NodeID, []bool) (sssp, error) {
	return func(dist []float64, parent []graph.NodeID, found []bool) (sssp, error) {
		err := search.DijkstraInto(context.Background(), c, src, dist, parent, found)
		n := min(len(dist), int(c.MaxNodeID()))
		return sssp{dist[:n], parent[:min(n, len(parent))], found[:min(n, len(found))]}, err
	}
}

func dijkstraBase(c *csr.CSR[float64], src graph.NodeID) oracle.Variant[sssp] {
	return oracle.Variant[sssp]{Name: "DijkstraInto", Run: func(context.Context) (sssp, error) {
		n := int(c.MaxNodeID())
		return dijkstraInto(c, src)(make([]float64, n), make([]graph.NodeID, n), make([]bool, n))
	}}
}

// ranks reads the distances of n ids from a source result as a dense vector,
// +Inf where not reached, and releases it.
func ranks(d *search.SourceDistances[float64], n int) []float64 {
	defer d.Release()
	out := make([]float64, n)
	for i := range out {
		out[i] = math.Inf(1)
		if w, ok := d.Distance(graph.NodeID(i)); ok {
			out[i] = w
		}
	}
	return out
}

func distances(g *oracle.Graph[float64]) oracle.Variant[[]float64] {
	return oracle.Variant[[]float64]{Name: "BellmanFord reference", Run: func(context.Context) ([]float64, error) {
		d, _ := oracle.BellmanFord(g, g.Source)
		out := make([]float64, g.N)
		for i := range out {
			out[i] = math.Inf(1)
			if w, ok := d.At(graph.NodeID(i)); ok {
				out[i] = w
			}
		}
		return out, nil
	}}
}

// TestDuelsAccept runs every duel harness on correct production entry points
// over random graphs and a store with ghost slots.
func TestDuelsAccept(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, d := range []oracle.Domain{oracle.DomainGhost, oracle.DomainPar, oracle.DomainRecip} {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			g := oracle.Generate[float64](r, d, oracle.Spec{N: 14})
			c := g.CSR(t)
			oracle.Duel(t, oracle.Variant[[]float64]{Name: "Closeness", Run: func(context.Context) ([]float64, error) { return centrality.Closeness(c), nil }},
				oracle.Variant[[]float64]{Name: "ClosenessCtx", Run: func(ctx context.Context) ([]float64, error) { return centrality.ClosenessCtx(ctx, c) }})
			oracle.DuelBuffers(t, r, g.N, dijkstraBase(c, g.Source), dijkstraInto(c, g.Source), nil)
			oracle.DuelParallel(t, oracle.Variant[[]float64]{Name: "Betweenness", Run: func(ctx context.Context) ([]float64, error) { return centrality.BetweennessCtx(ctx, c) }},
				g.LiveCount(),
				func(nw int) ([]float64, error) { return centrality.BetweennessParallelCtx(t.Context(), c, nw) },
				func(base, got []float64) error { return oracle.WithinRel(base, got, oracle.BrandesParallelTol(g.N)) })

			ls := oracle.LoadStore(t, env, g)
			if ls.Graph.Order() != g.Order() || len(ls.Graph.Arcs) != len(g.Arcs) {
				t.Fatalf("the store holds %d nodes and %d arcs, want %d and %d", ls.Graph.Order(), len(ls.Graph.Arcs), g.Order(), len(g.Arcs))
			}
			oracle.DuelSources(t, ls.Sources(t), distances(ls.Graph),
				func(ctx context.Context, src search.AdjacencySource[float64], budget *memtrack.Account) ([]float64, error) {
					d, err := search.DijkstraSource(ctx, src, ls.Graph.Source, budget)
					if err != nil {
						return nil, err
					}
					return ranks(d, ls.Graph.N), nil
				}, nil, nil)
			for _, proj := range []search.Projection{search.ProjectOutgoing, search.ProjectIncoming, search.ProjectUndirected} {
				oracle.DuelStore(t, ls, proj, centrality.HarmonicCtx[float64],
					func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) ([]float64, error) {
						return centrality.HarmonicStore(ctx, src, f, proj, b)
					})
			}
			revoked := func() bool { return true }
			(&oracle.Errors{
				Name: "HarmonicStore",
				Ctx: func(ctx context.Context) error {
					_, err := centrality.HarmonicStore(ctx, ls.CSRSource(nil), storecsr.Filter{}, search.ProjectOutgoing, oracle.NewAccount(t, 0))
					return err
				},
				Budget: func(ctx context.Context, b *memtrack.Account) error {
					_, err := centrality.HarmonicStore(ctx, ls.CSRSource(nil), storecsr.Filter{}, search.ProjectOutgoing, b)
					return err
				},
				Projection: func(ctx context.Context, proj search.Projection) error {
					_, err := centrality.HarmonicStore(ctx, ls.CSRSource(nil), storecsr.Filter{}, proj, oracle.NewAccount(t, 0))
					return err
				},
				Revoked: func(ctx context.Context) error {
					_, err := centrality.HarmonicStore(ctx, ls.CSRSource(revoked), storecsr.Filter{}, search.ProjectOutgoing, oracle.NewAccount(t, 0))
					return err
				},
			}).Check(t)
		})
	}
	bad := oracle.Generate[float64](r, oracle.DomainNonFinite, oracle.Spec{})
	cyclic := oracle.Generate[float64](r, oracle.DomainCyc, oracle.Spec{})
	acyclic := oracle.Generate[float64](r, oracle.DomainDAG, oracle.Spec{})
	topo := func(g *oracle.Graph[float64]) func(context.Context) error {
		c := g.CSR(t)
		return func(ctx context.Context) error { _, err := search.TopologicalSortCtx(ctx, c); return err }
	}
	(&oracle.Errors{
		Name: "TopologicalSortCtx", Ctx: topo(acyclic), Terminal: topo(cyclic), TerminalErr: search.ErrCycle,
		Refused: []oracle.Refusal{{Name: "non-finite weights", Want: search.ErrInvalidInput, Run: func() error {
			_, err := search.FloydWarshallCtx(t.Context(), bad.CSR(t))
			return err
		}}},
	}).Check(t)
}

// TestCancellationHarnessesAccept measures the documented granularity of three
// entry points, one per measuring method.
func TestCancellationHarnessesAccept(t *testing.T) {
	env := testfw.Begin(t)
	long := oracle.Convert[float64](chain(10_000))
	c := long.CSR(t)
	bound := oracle.GranularityOf("dijkstra").Bound(1)
	oracle.CheckSourceCancel(t, func() search.AdjacencySource[float64] { return search.NewCSRSource(c, nil) }, 100, bound,
		func(ctx context.Context, src search.AdjacencySource[float64]) error {
			d, err := search.DijkstraSource(ctx, src, 0, oracle.NewAccount(t, 0))
			if err == nil {
				d.Release()
			}
			return err
		})
	oracle.CheckVisitCancel(t, 50, oracle.GranularityOf("bfs").Bound(1), func(ctx context.Context, onVisit func()) error {
		return search.BFSCtx(ctx, c, 0, func(graph.NodeID, int) bool { onVisit(); return true })
	})
	g := oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 20})
	small := g.CSR(t)
	oracle.CheckPolls(t, g.LiveCount(), func(ctx context.Context) error { _, err := search.DijkstraAPSPCtx(ctx, small); return err })
	oracle.CheckPolls(t, g.LiveCount(), func(ctx context.Context) error { _, err := search.FloydWarshallCtx(ctx, small); return err })
	oracle.CheckPolls(t, 1, func(ctx context.Context) error { _, err := centrality.ClosenessCtx(ctx, small); return err })
}

// recorder is a testing.TB that records failures instead of reporting them; a
// fatal one ends the call through panic(fatal{}).
type recorder struct {
	testing.TB
	failures []string
}

type fatal struct{}

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	panic(fatal{})
}

// failuresOf returns the failures f reports.
func failuresOf(t *testing.T, f func(tb testing.TB)) []string {
	t.Helper()
	r := &recorder{TB: t}
	func() {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(fatal); !ok {
					panic(p)
				}
			}
		}()
		f(r)
	}()
	return r.failures
}

// TestErrorHarnessRejects feeds the error and cancellation harnesses entry
// points that break one clause each.
func TestErrorHarnessRejects(t *testing.T) {
	testfw.Begin(t)
	boom := errors.New("boom")
	ignoreCtx := func(context.Context) error { return nil }
	budgeted := func(need int64, leak bool, refusal error) func(context.Context, *memtrack.Account) error {
		return func(_ context.Context, b *memtrack.Account) error {
			if b == nil {
				return search.ErrNoBudget
			}
			if err := b.Reserve(need); err != nil {
				if refusal != nil {
					return refusal
				}
				return err
			}
			if !leak {
				b.Release(need)
			}
			return nil
		}
	}
	line := search.NewCSRSource(chain(500).CSR(t), nil)
	walk := func(ctx context.Context, src search.AdjacencySource[int64], poll int) error {
		for v := range graph.NodeID(499) {
			if poll > 0 && int(v)%poll == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			for range src.Out(ctx, v) { // the source counts the arc
			}
		}
		return nil
	}
	open := func() search.AdjacencySource[int64] { return line }
	for _, c := range []struct {
		name, want string
		run        func(tb testing.TB)
	}{
		{"context ignored", "cancelled context", func(tb testing.TB) { (&oracle.Errors{Ctx: ignoreCtx}).Check(tb) }},
		{"valid input refused", "a valid input is refused", func(tb testing.TB) {
			(&oracle.Errors{Ctx: func(context.Context) error { return boom }}).Check(tb)
		}},
		{"sentinel outranks cancellation", "terminal input under a cancelled context", func(tb testing.TB) {
			(&oracle.Errors{Terminal: func(context.Context) error { return search.ErrCycle }, TerminalErr: search.ErrCycle}).Check(tb)
		}},
		{"nil budget accepted", "nil budget", func(tb testing.TB) {
			(&oracle.Errors{Budget: func(_ context.Context, b *memtrack.Account) error {
				if b == nil {
					return nil
				}
				return budgeted(100, false, nil)(context.Background(), b)
			}}).Check(tb)
		}},
		{"budget leaked", "bytes still reserved", func(tb testing.TB) { (&oracle.Errors{Budget: budgeted(100, true, nil)}).Check(tb) }},
		{"budget not charged", "nothing is reserved", func(tb testing.TB) { (&oracle.Errors{Budget: budgeted(0, false, nil)}).Check(tb) }},
		{"wrong refusal", "want memtrack.ErrPoolExhausted", func(tb testing.TB) { (&oracle.Errors{Budget: budgeted(100, false, boom)}).Check(tb) }},
		{"projection accepted", "undeclared projection", func(tb testing.TB) {
			(&oracle.Errors{Projection: func(context.Context, search.Projection) error { return nil }}).Check(tb)
		}},
		{"revocation ignored", "revoked snapshot", func(tb testing.TB) { (&oracle.Errors{Revoked: ignoreCtx}).Check(tb) }},
		{"bad input accepted", "NaN weight", func(tb testing.TB) {
			(&oracle.Errors{Refused: []oracle.Refusal{{Name: "NaN weight", Run: func() error { return nil }, Want: search.ErrInvalidInput}}}).Check(tb)
		}},
		{"source: polls too rarely", "iterations after the cancellation", func(tb testing.TB) {
			oracle.CheckSourceCancel(tb, open, 10, 20, func(ctx context.Context, s search.AdjacencySource[int64]) error { return walk(ctx, s, 100) })
		}},
		{"source: never polls", "want context.Canceled", func(tb testing.TB) {
			oracle.CheckSourceCancel(tb, open, 10, 20, func(ctx context.Context, s search.AdjacencySource[int64]) error { return walk(ctx, s, 0) })
		}},
		{"source: graph too small", "vacuous", func(tb testing.TB) {
			oracle.CheckSourceCancel(tb, open, 10, 4096, func(ctx context.Context, s search.AdjacencySource[int64]) error { return walk(ctx, s, 1) })
		}},
		{"visit: continues", "visits after the cancellation", func(tb testing.TB) {
			oracle.CheckVisitCancel(tb, 5, 3, func(_ context.Context, onVisit func()) error {
				for range 50 {
					onVisit()
				}
				return nil
			})
		}},
		{"polls: too few", "want at least 10", func(tb testing.TB) { oracle.CheckPolls(tb, 10, func(ctx context.Context) error { return ctx.Err() }) }},
		{"polls: error dropped", "want context.Canceled", func(tb testing.TB) {
			oracle.CheckPolls(tb, 1, func(ctx context.Context) error { _ = ctx.Err(); return nil }) // drops the error on purpose
		}},
		{"polls: continues", "polled", func(tb testing.TB) {
			oracle.CheckPolls(tb, 1, func(ctx context.Context) error {
				err := ctx.Err()
				for range 5 {
					err = errors.Join(err, ctx.Err())
				}
				return err
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(failuresOf(t, c.run), "\n")
			if !strings.Contains(got, c.want) {
				t.Errorf("reported %q, want a failure about %q", got, c.want)
			}
		})
	}
}

// brokenDuels are duels that must fail; [TestDuelsReject] runs each in a child
// process, because a duel reports through subtests of a *testing.T.
func brokenDuels() map[string]func(t *testing.T, env *testfw.Env) {
	one := oracle.Variant[int]{Name: "base", Run: func(context.Context) (int, error) { return 1, nil }}
	return map[string]func(t *testing.T, env *testfw.Env){
		"value": func(t *testing.T, _ *testfw.Env) {
			oracle.Duel(t, one, oracle.Variant[int]{Name: "two", Run: func(context.Context) (int, error) { return 2, nil }})
		},
		"error": func(t *testing.T, _ *testfw.Env) {
			oracle.Duel(t, one, oracle.Variant[int]{Name: "refuses", Run: func(context.Context) (int, error) { return 1, search.ErrCycle }})
		},
		"parallel-nondeterministic": func(t *testing.T, _ *testfw.Env) {
			n := 0
			oracle.DuelParallel(t, one, 4, func(int) (int, error) { n++; return n, nil }, func(int, int) error { return nil })
		},
		"parallel-wrong": func(t *testing.T, _ *testfw.Env) {
			oracle.DuelParallel(t, one, 4, func(nw int) (int, error) { return min(nw, 2), nil }, nil)
		},
		"buffers-not-reset": func(t *testing.T, env *testfw.Env) {
			g := oracle.Generate[float64](env.Rand(), oracle.DomainDisc, oracle.Spec{})
			c := g.CSR(t)
			oracle.DuelBuffers(t, env.Rand(), g.N, dijkstraBase(c, g.Source), func(dist []float64, parent []graph.NodeID, found []bool) (sssp, error) {
				keep := found[len(found)-1]
				s, err := dijkstraInto(c, g.Source)(dist, parent, found)
				if err == nil {
					s.Found[g.Target] = keep
				}
				return s, err
			}, nil)
		},
		"buffers-too-small-accepted": func(t *testing.T, env *testfw.Env) {
			g := oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{})
			c := g.CSR(t)
			oracle.DuelBuffers(t, env.Rand(), g.N, dijkstraBase(c, g.Source), func([]float64, []graph.NodeID, []bool) (sssp, error) {
				return dijkstraBase(c, g.Source).Run(context.Background())
			}, nil)
		},
		"source-wrong-and-leaking": func(t *testing.T, env *testfw.Env) {
			g := oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{})
			oracle.DuelSources(t, []oracle.NamedSource[float64]{g.CSRSource(t)}, distances(g),
				func(_ context.Context, _ search.AdjacencySource[float64], b *memtrack.Account) ([]float64, error) {
					return nil, b.Reserve(8)
				}, nil, nil)
		},
		"store-wrong": func(t *testing.T, env *testfw.Env) {
			ls := oracle.LoadStore(t, env, oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{}))
			oracle.DuelStore(t, ls, search.ProjectOutgoing,
				func(_ context.Context, c *csr.CSR[int64]) (uint64, error) { return c.Size(), nil },
				func(context.Context, storecsr.Source[int64], storecsr.Filter, *memtrack.Account) (uint64, error) {
					return 0, nil
				})
		},
	}
}

// childDuel names the variable that selects the duel [TestBrokenDuelChild]
// runs.
const childDuel = "GOGRAPH_ORACLE_BROKEN_DUEL"

// TestBrokenDuelChild is the body [TestDuelsReject] runs in a child process; on
// its own it has nothing to do.
func TestBrokenDuelChild(t *testing.T) {
	env := testfw.Begin(t)
	if run, ok := brokenDuels()[os.Getenv(childDuel)]; ok {
		run(t, env)
	}
}

// TestDuelsReject checks that every broken duel fails its process with the
// expected message.
func TestDuelsReject(t *testing.T) {
	testfw.Begin(t)
	want := map[string]string{
		"value":                      "1 and 2",
		"error":                      "want none",
		"parallel-nondeterministic":  "two runs with equal worker counts",
		"parallel-wrong":             "against base",
		"buffers-not-reset":          "garbage-filled buffers",
		"buffers-too-small-accepted": "want ErrBufferTooSmall",
		"source-wrong-and-leaking":   "bytes still reserved",
		"store-wrong":                "store entry point against the CSR entry point",
	}
	for name := range brokenDuels() {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBrokenDuelChild$") //nolint:gosec // the test binary itself
			cmd.Env = append(os.Environ(), childDuel+"="+name)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !strings.Contains(string(out), "--- FAIL: TestBrokenDuelChild") {
				t.Fatalf("the broken duel did not fail: %v\n%s", err, out)
			}
			if want[name] == "" || !strings.Contains(string(out), want[name]) {
				t.Errorf("the failure does not mention %q:\n%s", want[name], out)
			}
		})
	}
}

// TestComparators checks the comparators on equal and on different inputs.
func TestComparators(t *testing.T) {
	testfw.Begin(t)
	type hidden struct{ x []float64 }
	nan := math.NaN()
	reject := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: a difference is accepted", name)
		}
	}
	accept := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	accept("Identical NaN", oracle.Identical(hidden{[]float64{nan}}, hidden{[]float64{nan}}))
	accept("Identical nil and empty", oracle.Identical([]int(nil), []int{}))
	reject("Identical zero signs", oracle.Identical(0.0, math.Copysign(0, -1)))
	reject("Identical unexported", oracle.Identical(hidden{[]float64{1}}, hidden{[]float64{2}}))
	reject("Identical map", oracle.Identical(map[int]int{1: 1}, map[int]int{1: 2}))
	accept("SamePartition", oracle.SamePartition([]int{5, 5, -1, 2}, []int{0, 0, -1, 9}))
	reject("SamePartition merged", oracle.SamePartition([]int{0, 0, 1}, []int{0, 0, 0}))
	reject("SamePartition ghost", oracle.SamePartition([]int{0, -1}, []int{0, 1}))
	accept("SameClasses", oracle.SameClasses([][]graph.NodeID{{2, 1}, {0}}, [][]graph.NodeID{{0}, {1, 2}}))
	reject("SameClasses", oracle.SameClasses([][]graph.NodeID{{2, 1}, {0}}, [][]graph.NodeID{{0, 1}, {2}}))
	accept("SameBag", oracle.SameBag([][]int{{1, 2}, {3}}, [][]int{{3}, {1, 2}}))
	reject("SameBag multiplicity", oracle.SameBag([][]int{{3}, {3}, {4}}, [][]int{{3}, {4}, {4}}))
	reject("WithinL1 NaN", oracle.WithinL1([]float64{1}, []float64{nan}, 1))
	reject("WithinRel", oracle.WithinRel([]float64{1}, []float64{1 + 1e-9}, 1e-10))
	accept("WithinRel", oracle.WithinRel([]float64{1}, []float64{1 + 1e-9}, 1e-8))
	reject("WithinAbs NaN", oracle.WithinAbs([]float64{1}, []float64{nan}, 1))
	canon, k := oracle.CanonicalLabels([]int{7, -1, 3, 7})
	if k != 2 || oracle.Identical([]int{0, -1, 1, 0}, canon) != nil {
		t.Errorf("CanonicalLabels = %v, %d", canon, k)
	}
	if _, err := oracle.LabelsOf(3, [][]graph.NodeID{{0, 1}, {1}}); err == nil {
		t.Error("LabelsOf: an id in two classes is accepted")
	}
}
