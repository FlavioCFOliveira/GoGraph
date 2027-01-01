package sssp

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

type account = *memtrack.Account

// readSource reads a source result of n ids and releases it.
func readSource[W oracle.Weight](d *search.SourceDistances[W], err error, n int) (answer[W], error) {
	if err != nil {
		return answer[W]{}, err
	}
	defer d.Release()
	a := read(d, n)
	reached := 0
	for _, f := range a.Found {
		if f {
			reached++
		}
	}
	if reached != d.Len() {
		return a, errors.New("Len differs from the number of ids found")
	}
	return a, nil
}

func dijkstraSource[W oracle.Weight](ctx context.Context, s search.AdjacencySource[W], src graph.NodeID, n int, b account) (answer[W], error) {
	d, err := search.DijkstraSource(ctx, s, src, b)
	return readSource(d, err, n)
}

func bellmanFordSource[W oracle.Weight](ctx context.Context, s search.AdjacencySource[W], src graph.NodeID, n int, b account) (answer[W], error) {
	d, err := search.BellmanFordSource(ctx, s, src, b)
	return readSource(d, err, n)
}

// TestSourcesAndStores duels every ...Source entry point over a CSRSource and
// the store's CursorSource, and every ...Store entry point, with the CSR entry
// point on the same graph.
func TestSourcesAndStores(t *testing.T) {
	testfw.Begin(t)
	nonNegative := []oracle.Domain{
		oracle.DomainGhost, oracle.DomainPar, oracle.DomainLoop, oracle.DomainTies, oracle.DomainDisc, oracle.DomainZeroW,
	}
	signed := []oracle.Domain{oracle.DomainNegW, oracle.DomainNegCycR, oracle.DomainNegCycU}
	forWeights(t, map[string]func(t *testing.T){
		"int64":   func(t *testing.T) { stores[int64](t, nonNegative, signed) },
		"float64": func(t *testing.T) { stores[float64](t, append(nonNegative, oracle.DomainNegZero), signed[:1]) },
	})
}

func stores[W oracle.StoreWeight](t *testing.T, nonNegative, signed []oracle.Domain) {
	for i, d := range append(append([]oracle.Domain{}, nonNegative...), signed...) {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			ls := oracle.LoadStore(t, env, oracle.Generate[W](env.Rand(), d, oracle.Spec{N: 16}))
			if i < len(nonNegative) {
				duelNonNegative(t, ls)
			}
			duelSigned(t, ls)
		})
	}
}

func duelNonNegative[W oracle.StoreWeight](t *testing.T, ls *oracle.LoadedStore[W]) {
	t.Helper()
	g := ls.Graph
	c, src := g.CSR(t), g.Source
	ref, _ := oracle.BellmanFord(g, src)
	values := func(_, got answer[W]) error { return judge(g, src, ref, got) }
	t.Run("DijkstraSource", func(t *testing.T) {
		oracle.DuelSources(t, ls.Sources(t),
			distances("DijkstraCtx", g.N, func(ctx context.Context) (*search.Distances[W], error) { return search.DijkstraCtx(ctx, c, src) }),
			func(ctx context.Context, s search.AdjacencySource[W], b account) (answer[W], error) {
				return dijkstraSource(ctx, s, src, g.N, b)
			}, values, values)
	})
	fractions := oracle.SeedRand(uint64(g.N)) // any fractions will do
	for _, dst := range []graph.NodeID{g.Target, src, graph.NodeID(g.N + 5)} {
		want, reached := ref.At(dst)
		judged := func(_, got route[W]) error { return judgeRoute(g, src, dst, want, reached, false, got, nil) }
		t.Run("AStarSource", func(t *testing.T) {
			h := heuristics(fractions, g, dst)[3] // admissible, not consistent
			oracle.DuelSources(t, ls.Sources(t), oracle.Variant[route[W]]{Name: "AStarCtx", Run: func(ctx context.Context) (route[W], error) {
				return wrap(search.AStarCtx(ctx, c, src, dst, h.h))
			}}, func(ctx context.Context, s search.AdjacencySource[W], b account) (route[W], error) {
				return wrap(search.AStarSource(ctx, s, src, dst, h.h, b))
			}, judged, judged)
		})
		t.Run("BidirectionalDijkstraSource", func(t *testing.T) {
			oracle.DuelSources(t, ls.Sources(t), oracle.Variant[route[W]]{Name: "BidirectionalDijkstra", Run: func(context.Context) (route[W], error) {
				return wrap(search.BidirectionalDijkstra(c, src, dst))
			}}, func(ctx context.Context, s search.AdjacencySource[W], b account) (route[W], error) {
				return wrap(search.BidirectionalDijkstraSource(ctx, s, src, dst, b))
			}, judged, judged)
		})
	}
	t.Run("DijkstraAPSPStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, search.DijkstraAPSPCtx[W], search.DijkstraAPSPStore[W])
	})
}

func duelSigned[W oracle.StoreWeight](t *testing.T, ls *oracle.LoadedStore[W]) {
	t.Helper()
	g := ls.Graph
	c := g.CSR(t)
	for _, src := range []graph.NodeID{g.Source, graph.NodeID(g.N + 2)} {
		ref, _ := refer(g, src)
		values := func(_, got answer[W]) error { return judge(g, src, ref, got) }
		t.Run("BellmanFordSource", func(t *testing.T) {
			oracle.DuelSources(t, ls.Sources(t),
				distances("BellmanFordCtx", g.N, func(ctx context.Context) (*search.Distances[W], error) { return search.BellmanFordCtx(ctx, c, src) }),
				func(ctx context.Context, s search.AdjacencySource[W], b account) (answer[W], error) {
					return bellmanFordSource(ctx, s, src, g.N, b)
				}, values, values)
		})
	}
	t.Run("FloydWarshallStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, search.FloydWarshallCtx[W], search.FloydWarshallStore[W])
	})
	t.Run("JohnsonAPSPStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, search.JohnsonAPSPCtx[W], search.JohnsonAPSPStore[W])
	})
	for _, nw := range []int{0, 1, 3} {
		t.Run("ParallelStore", func(t *testing.T) {
			oracle.DuelStore(t, ls, search.ProjectOutgoing, search.FloydWarshallCtx[W],
				func(ctx context.Context, s storecsr.Source[W], f storecsr.Filter, b account) (*search.APSP[W], error) {
					return search.FloydWarshallParallelStore(ctx, s, f, b, nw)
				})
			oracle.DuelStore(t, ls, search.ProjectOutgoing, search.JohnsonAPSPCtx[W],
				func(ctx context.Context, s storecsr.Source[W], f storecsr.Filter, b account) (*search.APSP[W], error) {
					return search.JohnsonAPSPParallelStore(ctx, s, f, b, nw)
				})
		})
	}
}

type (
	csrF    = *csr.CSR[float64]
	sourceF = search.AdjacencySource[float64]
	storedF = storecsr.Source[float64]
)

func zeroH(graph.NodeID) float64 { return 0 }

// second drops the first result of an entry point.
func second[R any](_ R, err error) error { return err }

// third drops the first two results of an entry point.
func third[P, C any](_ P, _ C, err error) error { return err }

// csrEntry is a CSR entry point as an error contract sees it; the endpoints are
// those of the input graph.
type csrEntry struct {
	name string
	// negative is the refusal of a negative weight, nil when it is accepted.
	negative error
	// cycle reports that a negative cycle is refused with ErrNegativeCycle.
	cycle bool
	run   func(ctx context.Context, c csrF, src, dst graph.NodeID) error
}

func csrEntries() []csrEntry {
	buffers := func(c csrF) ([]float64, []graph.NodeID, []bool) {
		n := int(c.MaxNodeID())
		return make([]float64, n), make([]graph.NodeID, n), make([]bool, n)
	}
	return []csrEntry{
		{"DijkstraCtx", search.ErrNegativeWeight, false, func(ctx context.Context, c csrF, src, _ graph.NodeID) error {
			return second(search.DijkstraCtx(ctx, c, src))
		}},
		{"DijkstraInto", search.ErrNegativeWeight, false, func(ctx context.Context, c csrF, src, _ graph.NodeID) error {
			dist, parent, found := buffers(c)
			return search.DijkstraInto(ctx, c, src, dist, parent, found)
		}},
		{"NewSSSP", search.ErrNegativeWeight, false, func(ctx context.Context, c csrF, src, _ graph.NodeID) error {
			engine, err := search.NewSSSP(c)
			if err != nil {
				return err
			}
			return second(engine.FromCtx(ctx, src))
		}},
		{"AStarCtx", search.ErrNegativeWeight, false, func(ctx context.Context, c csrF, src, dst graph.NodeID) error {
			return third(search.AStarCtx(ctx, c, src, dst, zeroH))
		}},
		{"AStarInto", search.ErrNegativeWeight, false, func(ctx context.Context, c csrF, src, dst graph.NodeID) error {
			dist, parent, found := buffers(c)
			var nodes []graph.NodeID
			return second(search.AStarInto(ctx, c, src, dst, zeroH, dist, parent, found, &nodes))
		}},
		{"BidirectionalDijkstraOnCtx", search.ErrNegativeWeight, false, func(ctx context.Context, c csrF, src, dst graph.NodeID) error {
			return third(search.BidirectionalDijkstraOnCtx(ctx, c, c.BuildReverse(), src, dst))
		}},
		{"BellmanFordCtx", nil, true, func(ctx context.Context, c csrF, src, _ graph.NodeID) error {
			return second(search.BellmanFordCtx(ctx, c, src))
		}},
		{"BellmanFordInto", nil, true, func(ctx context.Context, c csrF, src, _ graph.NodeID) error {
			dist, parent, found := buffers(c)
			return search.BellmanFordInto(ctx, c, src, dist, parent, found)
		}},
		{"FloydWarshallCtx", nil, true, func(ctx context.Context, c csrF, _, _ graph.NodeID) error {
			return second(search.FloydWarshallCtx(ctx, c))
		}},
		{"FloydWarshallParallelCtx", nil, true, func(ctx context.Context, c csrF, _, _ graph.NodeID) error {
			return second(search.FloydWarshallParallelCtx(ctx, c, 3))
		}},
		{"JohnsonAPSPCtx", nil, true, func(ctx context.Context, c csrF, _, _ graph.NodeID) error {
			return second(search.JohnsonAPSPCtx(ctx, c))
		}},
		{"JohnsonAPSPParallelCtx", nil, true, func(ctx context.Context, c csrF, _, _ graph.NodeID) error {
			return second(search.JohnsonAPSPParallelCtx(ctx, c, 3))
		}},
		{"DijkstraAPSPCtx", search.ErrNegativeEdgeAPSP, false, func(ctx context.Context, c csrF, _, _ graph.NodeID) error {
			return second(search.DijkstraAPSPCtx(ctx, c))
		}},
	}
}

// poison returns g with weight w on arc i.
func poison(g *oracle.Graph[float64], i int, w float64) *oracle.Graph[float64] {
	h := g.Clone()
	h.Arcs[i].W = w
	return h
}

func TestCSRErrors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := oracle.Generate[float64](r, oracle.DomainCyc, oracle.Spec{N: 16})
	c := g.CSR(t)
	cyclic := oracle.Generate[float64](r, oracle.DomainNegCycR, oracle.Spec{N: 16})
	for _, e := range csrEntries() {
		t.Run(e.name, func(t *testing.T) {
			testfw.Begin(t)
			on := func(h *oracle.Graph[float64]) func() error {
				hc := h.CSR(t)
				return func() error { return e.run(context.Background(), hc, h.Source, h.Target) }
			}
			contract := &oracle.Errors{Name: e.name, Ctx: func(ctx context.Context) error { return e.run(ctx, c, g.Source, g.Target) }}
			i := r.IntN(len(g.Arcs))
			for name, w := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
				contract.Refused = append(contract.Refused, oracle.Refusal{Name: name, Want: search.ErrInvalidInput, Run: on(poison(g, i, w))})
			}
			if e.negative != nil {
				contract.Refused = append(contract.Refused, oracle.Refusal{Name: "negative weight", Want: e.negative, Run: on(poison(g, i, -0.5))})
			}
			if e.cycle {
				cc := cyclic.CSR(t)
				contract.Terminal = func(ctx context.Context) error { return e.run(ctx, cc, cyclic.Source, cyclic.Target) }
				contract.TerminalErr = search.ErrNegativeCycle
			}
			contract.Check(t)
		})
	}
	for _, e := range signedEntries[float64]() {
		m, err := e.run(t.Context(), poison(g, 0, math.NaN()).CSR(t))
		if err := refused(e, m, err, search.ErrInvalidInput); err != nil {
			t.Errorf("%s with a NaN weight: %v", e.name, err)
		}
	}
}

// sourceEntry is a ...Source entry point as an error contract sees it.
type sourceEntry struct {
	name     string
	negative error
	run      func(ctx context.Context, s sourceF, src, dst graph.NodeID, b account) error
}

func sourceEntries() []sourceEntry {
	release := func(d *search.SourceDistances[float64], err error) error {
		if err == nil {
			d.Release()
		}
		return err
	}
	return []sourceEntry{
		{"DijkstraSource", search.ErrNegativeWeight, func(ctx context.Context, s sourceF, src, _ graph.NodeID, b account) error {
			return release(search.DijkstraSource(ctx, s, src, b))
		}},
		{"BellmanFordSource", nil, func(ctx context.Context, s sourceF, src, _ graph.NodeID, b account) error {
			return release(search.BellmanFordSource(ctx, s, src, b))
		}},
		{"AStarSource", search.ErrNegativeWeight, func(ctx context.Context, s sourceF, src, dst graph.NodeID, b account) error {
			return third(search.AStarSource(ctx, s, src, dst, zeroH, b))
		}},
		{"BidirectionalDijkstraSource", search.ErrNegativeWeight, func(ctx context.Context, s sourceF, src, dst graph.NodeID, b account) error {
			return third(search.BidirectionalDijkstraSource(ctx, s, src, dst, b))
		}},
	}
}

// chain returns 0→1→…→n−1 with weights 1.
func chain(n int) *oracle.Graph[float64] {
	g := &oracle.Graph[float64]{N: n, Target: graph.NodeID(n - 1)}
	for i := range n - 1 {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: graph.NodeID(i), To: graph.NodeID(i + 1), W: 1})
	}
	return g
}

func TestSourceErrors(t *testing.T) {
	env := testfw.Begin(t)
	ls := oracle.LoadStore(t, env, oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 14}))
	g := ls.Graph
	long := chain(15_000)
	forward, backward := long.CSR(t), long.CSR(t).BuildReverse()
	for _, e := range sourceEntries() {
		t.Run(e.name, func(t *testing.T) {
			testfw.Begin(t)
			run := func(ctx context.Context, b account) error {
				return e.run(ctx, ls.CursorSource(t).Source, g.Source, g.Target, b)
			}
			// The first arc out of the source is always read; so are, for a
			// backward search, the arcs into the target.
			line := chain(4)
			on := func(h *oracle.Graph[float64]) func() error {
				c := h.CSR(t)
				return func() error {
					return e.run(context.Background(), search.NewCSRSource(c, c.BuildReverse()), 0, 3, oracle.NewAccount(t, 0))
				}
			}
			contract := &oracle.Errors{
				Name:   e.name,
				Ctx:    func(ctx context.Context) error { return run(ctx, oracle.NewAccount(t, 0)) },
				Budget: run,
				Revoked: func(ctx context.Context) error {
					return e.run(ctx, revokedSource(t, ls), g.Source, g.Target, oracle.NewAccount(t, 0))
				},
			}
			for name, w := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
				contract.Refused = append(contract.Refused, oracle.Refusal{Name: name, Want: search.ErrInvalidInput, Run: on(poison(line, 0, w))})
			}
			if e.negative != nil {
				contract.Refused = append(contract.Refused, oracle.Refusal{Name: "negative weight", Want: e.negative, Run: on(poison(line, 0, -1))})
			}
			contract.Check(t)
			// Only relaxed weights are checked: a NaN in another component is not
			// met.
			apart := line.Union(poison(chain(2), 0, math.NaN()))
			if err := on(apart)(); err != nil {
				t.Errorf("a NaN weight out of reach is reported: %v", err)
			}
			oracle.CheckSourceCancel(t, func() sourceF { return search.NewCSRSource(forward, backward) }, 100, oracle.GranularityOf("dijkstra").Steps,
				func(ctx context.Context, s sourceF) error {
					return e.run(ctx, s, 0, long.Target, oracle.NewAccount(t, 0))
				})
		})
	}
}

// revokedSource is a cursor source over ls whose snapshot is revoked.
func revokedSource(t *testing.T, ls *oracle.LoadedStore[float64]) sourceF {
	t.Helper()
	s := ls.CSRSource(func() bool { return true })
	src, err := search.NewCursorSource(search.CursorConfig[float64]{
		Kernel: s.Kernel, Snapshot: s.Snapshot, Decode: s.Decode, Revoked: s.Revoked,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return src
}

func TestStoreErrors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	plain := oracle.LoadStore(t, env, oracle.Generate[float64](r, oracle.DomainCyc, oracle.Spec{N: 12}))
	cyclic := oracle.LoadStore(t, env, oracle.Generate[float64](r, oracle.DomainNegCycR, oracle.Spec{N: 12}))
	for name, run := range map[string]func(ctx context.Context, s storedF, b account) error{
		"FloydWarshallStore": func(ctx context.Context, s storedF, b account) error {
			return second(search.FloydWarshallStore(ctx, s, storecsr.Filter{}, b))
		},
		"FloydWarshallParallelStore": func(ctx context.Context, s storedF, b account) error {
			return second(search.FloydWarshallParallelStore(ctx, s, storecsr.Filter{}, b, 2))
		},
		"JohnsonAPSPStore": func(ctx context.Context, s storedF, b account) error {
			return second(search.JohnsonAPSPStore(ctx, s, storecsr.Filter{}, b))
		},
		"JohnsonAPSPParallelStore": func(ctx context.Context, s storedF, b account) error {
			return second(search.JohnsonAPSPParallelStore(ctx, s, storecsr.Filter{}, b, 2))
		},
		"DijkstraAPSPStore": func(ctx context.Context, s storedF, b account) error {
			return second(search.DijkstraAPSPStore(ctx, s, storecsr.Filter{}, b))
		},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			contract := &oracle.Errors{
				Name:     name,
				Ctx:      func(ctx context.Context) error { return run(ctx, plain.CSRSource(nil), oracle.NewAccount(t, 0)) },
				Budget:   func(ctx context.Context, b account) error { return run(ctx, plain.CSRSource(nil), b) },
				Terminal: func(ctx context.Context) error { return run(ctx, cyclic.CSRSource(nil), oracle.NewAccount(t, 0)) },
				Revoked: func(ctx context.Context) error {
					return run(ctx, plain.CSRSource(func() bool { return true }), oracle.NewAccount(t, 0))
				},
				TerminalErr: search.ErrNegativeCycle,
			}
			if name == "DijkstraAPSPStore" {
				contract.TerminalErr = search.ErrNegativeEdgeAPSP
			}
			contract.Check(t)
		})
	}
}

// TestCancellationPolls counts the context polls of the serial entry points
// against the granularity their documentation states.
func TestCancellationPolls(t *testing.T) {
	env := testfw.Begin(t)
	long := chain(15_000)
	c := long.CSR(t)
	pops := long.N / oracle.GranularityOf("dijkstra").Steps
	g := oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 30})
	small := g.CSR(t)
	least := map[string]int{
		"DijkstraCtx": pops, "DijkstraInto": pops, "NewSSSP": pops, "AStarCtx": pops, "AStarInto": pops,
		"BidirectionalDijkstraOnCtx": pops, "BellmanFordCtx": pops, "BellmanFordInto": pops,
		"FloydWarshallCtx": g.LiveCount(), "JohnsonAPSPCtx": g.LiveCount() + 1, "DijkstraAPSPCtx": g.LiveCount(),
	}
	checked := 0
	for _, e := range csrEntries() {
		want, serial := least[e.name]
		if !serial {
			continue // the parallel entry points poll from several goroutines
		}
		t.Run(e.name, func(t *testing.T) {
			testfw.Begin(t)
			if want == pops {
				oracle.CheckPolls(t, want, func(ctx context.Context) error { return e.run(ctx, c, 0, long.Target) })
				return
			}
			oracle.CheckPolls(t, want, func(ctx context.Context) error { return e.run(ctx, small, g.Source, g.Target) })
		})
		checked++
	}
	if checked != len(least) {
		t.Errorf("%d entry points checked, want %d", checked, len(least))
	}
}
