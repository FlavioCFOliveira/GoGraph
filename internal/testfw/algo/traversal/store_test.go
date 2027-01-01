package traversal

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

type (
	source  = search.AdjacencySource[int64]
	account = *memtrack.Account
	stored  = storecsr.Source[int64]
	filter  = storecsr.Filter
)

func sourceVisits(run func(ctx context.Context, s source, src graph.NodeID, b account, visit func(graph.NodeID, int) bool) error,
	src graph.NodeID,
) func(ctx context.Context, s source, b account) ([]oracle.Visit, error) {
	return func(ctx context.Context, s source, b account) ([]oracle.Visit, error) {
		return record(walk{run: func(_ context.Context, v visitor) error { return run(ctx, s, src, b, v) }})
	}
}

// TestSourcesAndStores duels every ...Source entry point over a CSRSource and
// the store's CursorSource, and every ...Store entry point, with the CSR entry
// point on the same graph.
func TestSourcesAndStores(t *testing.T) {
	testfw.Begin(t)
	domains := []oracle.Domain{
		oracle.DomainGhost, oracle.DomainIso, oracle.DomainLoop, oracle.DomainPar, oracle.DomainRecip,
		oracle.DomainDisc, oracle.DomainDAG, oracle.DomainCyc,
	}
	for _, d := range domains {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			ls := oracle.LoadStore(t, env, oracle.Generate[int64](env.Rand(), d, oracle.Spec{N: 16}))
			duelSources(t, ls)
			duelStores(t, ls)
		})
	}
}

func duelSources(t *testing.T, ls *oracle.LoadedStore[int64]) {
	t.Helper()
	g := ls.Graph
	c, src := g.CSR(t), g.Source
	base := func(w walk) oracle.Variant[[]oracle.Visit] {
		return oracle.Variant[[]oracle.Visit]{Name: w.name, Run: func(context.Context) ([]oracle.Visit, error) { return record(w) }}
	}
	t.Run("BFSSource", func(t *testing.T) {
		oracle.DuelSources(t, ls.Sources(t), base(bfsWalks(c, src)[1]), sourceVisits(search.BFSSource[int64], src),
			nil, func(_, got []oracle.Visit) error { return judgeDepths(g, src, got) })
	})
	t.Run("DFSSource", func(t *testing.T) {
		oracle.DuelSources(t, ls.Sources(t), base(dfsWalks(c, src)[1]), sourceVisits(search.DFSSource[int64], src),
			nil, func(want, got []oracle.Visit) error {
				if len(want) != len(got) {
					return errors.New("another number of visits")
				}
				return oracle.CheckDFS(g, src, got)
			})
	})
	t.Run("BiBFSSource", func(t *testing.T) {
		for _, dst := range []graph.NodeID{g.Target, src, graph.NodeID(g.N + 9), graph.NodeID(g.N / 2)} {
			if dst < graph.NodeID(g.N) && g.Ghost[dst] {
				continue // absent from the store, present in the id range of a CSR
			}
			hops := -1
			if dst < graph.NodeID(g.N) {
				hops = oracle.Hops(g, src)[dst]
			}
			oracle.DuelSources(t, ls.Sources(t), oracle.Variant[[]graph.NodeID]{Name: "BiBFSOnCtx", Run: func(ctx context.Context) ([]graph.NodeID, error) {
				return search.BiBFSOnCtx(ctx, c, c.BuildReverse(), src, dst)
			}}, func(ctx context.Context, s source, b account) ([]graph.NodeID, error) {
				return search.BiBFSSource(ctx, s, src, dst, b)
			}, nil, func(_, got []graph.NodeID) error { return judgeHopPath(g, src, dst, hops, got, nil) })
		}
	})
}

func duelStores(t *testing.T, ls *oracle.LoadedStore[int64]) {
	t.Helper()
	wccOnCSR := func(ctx context.Context, c *csr.CSR[int64]) (components, error) {
		return wrapWCC(search.WCCCtx(ctx, c))
	}
	t.Run("WCCStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, wccOnCSR,
			func(ctx context.Context, s stored, f filter, b account) (components, error) {
				return wrapWCC(search.WCCStore(ctx, s, f, b))
			})
	})
	t.Run("WCCParallelStore", func(t *testing.T) {
		for _, nw := range oracle.WorkerCounts(ls.Graph.LiveCount()) {
			oracle.DuelStore(t, ls, search.ProjectOutgoing, wccOnCSR,
				func(ctx context.Context, s stored, f filter, b account) (components, error) {
					return wrapWCC(search.WCCParallelStore(ctx, s, f, b, nw))
				})
		}
	})
	t.Run("TarjanSCCStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, search.TarjanSCCCtx[int64], search.TarjanSCCStore[int64])
	})
	t.Run("TopologicalSortStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, search.TopologicalSortCtx[int64], search.TopologicalSortStore[int64])
	})
	t.Run("TransitiveClosureStore", func(t *testing.T) {
		oracle.DuelStore(t, ls, search.ProjectOutgoing, search.TransitiveClosureCtx[int64], search.TransitiveClosureStore[int64])
	})
}

// TestErrors checks the error contract of every cancellable or budgeted entry
// point.
func TestErrors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	acyclic := oracle.LoadStore(t, env, oracle.Generate[int64](r, oracle.DomainDAG, oracle.Spec{N: 14}))
	cyclic := oracle.LoadStore(t, env, oracle.Generate[int64](r, oracle.DomainCyc, oracle.Spec{N: 14}))

	storeErrors := func(name string, ls *oracle.LoadedStore[int64], run func(ctx context.Context, s stored, b account) error) *oracle.Errors {
		return &oracle.Errors{
			Name:   name,
			Ctx:    func(ctx context.Context) error { return run(ctx, ls.CSRSource(nil), oracle.NewAccount(t, 0)) },
			Budget: func(ctx context.Context, b account) error { return run(ctx, ls.CSRSource(nil), b) },
			Revoked: func(ctx context.Context) error {
				return run(ctx, ls.CSRSource(func() bool { return true }), oracle.NewAccount(t, 0))
			},
		}
	}
	topo := func(ctx context.Context, s stored, b account) error {
		_, err := search.TopologicalSortStore(ctx, s, filter{}, b)
		return err
	}
	topoErrors := storeErrors("TopologicalSortStore", acyclic, topo)
	topoErrors.Terminal = func(ctx context.Context) error {
		return topo(ctx, cyclic.CSRSource(nil), oracle.NewAccount(t, 0))
	}
	topoErrors.TerminalErr = search.ErrCycle
	contracts := []*oracle.Errors{
		topoErrors,
		storeErrors("WCCStore", cyclic, func(ctx context.Context, s stored, b account) error {
			_, _, err := search.WCCStore(ctx, s, filter{}, b)
			return err
		}),
		storeErrors("WCCParallelStore", cyclic, func(ctx context.Context, s stored, b account) error {
			_, _, err := search.WCCParallelStore(ctx, s, filter{}, b, 2)
			return err
		}),
		storeErrors("TarjanSCCStore", cyclic, func(ctx context.Context, s stored, b account) error {
			_, err := search.TarjanSCCStore(ctx, s, filter{}, b)
			return err
		}),
		storeErrors("TransitiveClosureStore", cyclic, func(ctx context.Context, s stored, b account) error {
			_, err := search.TransitiveClosureStore(ctx, s, filter{}, b)
			return err
		}),
	}

	src, dst := cyclic.Graph.Source, cyclic.Graph.Target
	all := func(graph.NodeID, int) bool { return true }
	for name, run := range map[string]func(ctx context.Context, s source, b account) error{
		"BFSSource": func(ctx context.Context, s source, b account) error { return search.BFSSource(ctx, s, src, b, all) },
		"DFSSource": func(ctx context.Context, s source, b account) error { return search.DFSSource(ctx, s, src, b, all) },
		"BiBFSSource": func(ctx context.Context, s source, b account) error {
			_, err := search.BiBFSSource(ctx, s, src, dst, b)
			return err
		},
	} {
		contracts = append(contracts, &oracle.Errors{
			Name: name,
			Ctx: func(ctx context.Context) error {
				return run(ctx, cyclic.CursorSource(t).Source, oracle.NewAccount(t, 0))
			},
			Budget: func(ctx context.Context, b account) error { return run(ctx, cyclic.CursorSource(t).Source, b) },
			Revoked: func(ctx context.Context) error {
				return run(ctx, revokedSource(t, cyclic), oracle.NewAccount(t, 0))
			},
		})
	}

	dag, cyc := acyclic.Graph.CSR(t), cyclic.Graph.CSR(t)
	contracts = append(contracts, &oracle.Errors{
		Name:        "TopologicalSortCtx",
		Ctx:         func(ctx context.Context) error { _, err := search.TopologicalSortCtx(ctx, dag); return err },
		Terminal:    func(ctx context.Context) error { _, err := search.TopologicalSortCtx(ctx, cyc); return err },
		TerminalErr: search.ErrCycle,
	}, &oracle.Errors{
		Name: "WCCParallelCtx",
		Ctx:  func(ctx context.Context) error { _, _, err := search.WCCParallelCtx(ctx, cyc, 4); return err },
	})
	for _, e := range contracts {
		t.Run(e.Name, func(t *testing.T) { testfw.Begin(t); e.Check(t) })
	}
}

// revokedSource is a cursor source over ls whose snapshot is revoked.
func revokedSource(t *testing.T, ls *oracle.LoadedStore[int64]) source {
	t.Helper()
	s := ls.CSRSource(func() bool { return true })
	src, err := search.NewCursorSource(search.CursorConfig[int64]{
		Kernel: s.Kernel, Snapshot: s.Snapshot, Decode: s.Decode, Revoked: s.Revoked,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return src
}

// path returns 0→1→…→n−1.
func path(n int) *oracle.Graph[int64] {
	g := &oracle.Graph[int64]{N: n, Target: graph.NodeID(n - 1)}
	for i := range n - 1 {
		g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: graph.NodeID(i), To: graph.NodeID(i + 1), W: 1})
	}
	return g
}

// TestCancellation measures how much work each entry point still does after its
// context is cancelled, against the granularity its documentation states.
func TestCancellation(t *testing.T) {
	env := testfw.Begin(t)
	long := path(10_000)
	c := long.CSR(t)
	sym := c.BuildSymmetric()
	rev := c.BuildReverse()
	steps := oracle.GranularityOf("dfs").Steps
	all := func(graph.NodeID, int) bool { return true }

	t.Run("polls", func(t *testing.T) {
		g := oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 40})
		small := g.CSR(t)
		levels := 1 + oracle.BFS(g, g.Source)[g.N-1].Depth
		f := openFile(t, env.TempDir(), small)
		defer f.Close()
		for name, row := range map[string]struct {
			min int
			run func(ctx context.Context) error
		}{
			"BFSCtx":        {levels, func(ctx context.Context) error { return search.BFSCtx(ctx, small, g.Source, all) }},
			"extern.BFSCtx": {levels, func(ctx context.Context) error { return externWalks(f, g.Source)[1].run(ctx, all) }},
			// On a path the frontier has one or two ids, so each step is one
			// level; the pull phase polls once more per 4096 ids scanned.
			"BFSDirectionOptCtx": {len(oracle.BFS(path(300), 0)), func(ctx context.Context) error {
				return search.BFSDirectionOptCtx(ctx, path(300).CSR(t).BuildSymmetric(), 0, all)
			}},
			"DFSCtx":             {long.N / steps, func(ctx context.Context) error { return search.DFSCtx(ctx, c, 0, all) }},
			"BiBFSCtx":           {99, func(ctx context.Context) error { _, err := search.BiBFSCtx(ctx, sym, 0, 99); return err }},
			"BiBFSOnCtx":         {99, func(ctx context.Context) error { _, err := search.BiBFSOnCtx(ctx, c, rev, 0, 99); return err }},
			"TopologicalSortCtx": {long.N / steps, func(ctx context.Context) error { _, err := search.TopologicalSortCtx(ctx, c); return err }},
			// One cycle is a single root: only the inner check bounds it.
			"TarjanSCCCtx": {long.N / steps, func(ctx context.Context) error {
				_, err := search.TarjanSCCCtx(ctx, sym)
				return err
			}},
			"WCCCtx":               {2, func(ctx context.Context) error { _, _, err := search.WCCCtx(ctx, c); return err }}, // before each of its two sweeps
			"TransitiveClosureCtx": {g.LiveCount(), func(ctx context.Context) error { _, err := search.TransitiveClosureCtx(ctx, small); return err }},
		} {
			t.Run(name, func(t *testing.T) { testfw.Begin(t); oracle.CheckPolls(t, row.min, row.run) })
		}
	})
	t.Run("visits", func(t *testing.T) {
		testfw.Begin(t)
		for _, row := range []struct {
			w     walk
			bound int
		}{
			{bfsWalks(c, 0)[1], oracle.GranularityOf("bfs").Bound(1)},
			{directionOptWalks(sym, 0)[1], oracle.GranularityOf("bfs-do").Bound(1)},
			{dfsWalks(c, 0)[1], steps},
		} {
			oracle.CheckVisitCancel(t, 100, row.bound, func(ctx context.Context, onVisit func()) error {
				return row.w.run(ctx, func(graph.NodeID, int) bool { onVisit(); return true })
			})
		}
	})
	t.Run("sources", func(t *testing.T) {
		testfw.Begin(t)
		open := func() source { return search.NewCSRSource(c, rev) }
		for _, row := range []struct {
			bound int
			run   func(ctx context.Context, s source) error
		}{
			{oracle.GranularityOf("bfs").Bound(1), func(ctx context.Context, s source) error {
				return search.BFSSource(ctx, s, 0, oracle.NewAccount(t, 0), all)
			}},
			{steps, func(ctx context.Context, s source) error {
				return search.DFSSource(ctx, s, 0, oracle.NewAccount(t, 0), all)
			}},
			{oracle.GranularityOf("bibfs").Bound(1), func(ctx context.Context, s source) error {
				_, err := search.BiBFSSource(ctx, s, 0, graph.NodeID(math.MaxInt16/4), oracle.NewAccount(t, 0))
				return err
			}},
		} {
			oracle.CheckSourceCancel(t, open, 100, row.bound, row.run)
		}
	})
}
