package kshortest

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

type (
	account = *memtrack.Account
	source  = search.AdjacencySource[float64]
	answer  = []search.YenPath[float64]
)

// sourceEntry is a ...Source entry point with its CSR counterpart.
type sourceEntry struct {
	name  string
	onCSR func(ctx context.Context, c *csr.CSR[float64], src, dst graph.NodeID, k int) (answer, error)
	run   func(ctx context.Context, s source, src, dst graph.NodeID, k int, b account) (answer, error)
	// read is the graph whose simple paths the algorithm enumerates.
	read func(g *oracle.Graph[float64]) *oracle.Graph[float64]
}

func sourceEntries() []sourceEntry {
	return []sourceEntry{
		{"YenKShortestSource", search.YenKShortestCtx[float64], search.YenKShortestSource[float64], (*oracle.Graph[float64]).MinCollapse},
		{"KShortestPathsLooplessSource", search.KShortestPathsLooplessCtx[float64], looplessSource, (*oracle.Graph[float64]).Clone},
	}
}

func looplessSource(ctx context.Context, s source, src, dst graph.NodeID, k int, b account) (answer, error) {
	return search.KShortestPathsLooplessSource(ctx, s, src, dst, k, search.KShortestPathsLooplessOpts{}, b)
}

// TestSources duels the ...Source entry points over a CSRSource and the store's
// CursorSource with the CSR entry points: equal costs, and paths by
// certificate, because tied paths may differ.
func TestSources(t *testing.T) {
	testfw.Begin(t)
	for _, d := range []oracle.Domain{
		oracle.DomainGhost, oracle.DomainPar, oracle.DomainRecip, oracle.DomainDisc, oracle.DomainTies, oracle.DomainLoop, oracle.DomainCyc,
	} {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			ls := oracle.LoadStore(t, env, oracle.Generate[float64](env.Rand(), d, oracle.Spec{N: 8}))
			g := ls.Graph
			c, src := g.CSR(t), g.Source
			compared := 0
			for _, e := range sourceEntries() {
				for _, dst := range []graph.NodeID{g.Target, src} {
					all, complete := oracle.SimplePaths(e.read(g), src, dst, limit)
					if !complete {
						continue
					}
					for _, k := range []int{0, 1, 5} {
						judged := func(_, got answer) error { return judge(all, k, got, nil) }
						t.Run(e.name, func(t *testing.T) {
							oracle.DuelSources(t, ls.Sources(t), oracle.Variant[answer]{Name: "the CSR entry point", Run: func(ctx context.Context) (answer, error) {
								return e.onCSR(ctx, c, src, dst, k)
							}}, func(ctx context.Context, s source, b account) (answer, error) {
								return e.run(ctx, s, src, dst, k, b)
							}, judged, judged)
						})
						compared++
					}
				}
				absent := graph.NodeID(g.N + 3)
				for _, s := range ls.Sources(t) {
					for _, p := range [][2]graph.NodeID{{src, absent}, {absent, src}} {
						if got, err := e.run(t.Context(), s.Source, p[0], p[1], 3, oracle.NewAccount(t, 0)); got != nil || err != nil {
							t.Errorf("%s over %s, absent endpoint: %d paths, error %v, want none", e.name, s.Name, len(got), err)
						}
					}
				}
			}
			if compared == 0 {
				t.Error("no answer was compared")
			}
		})
	}
}

func weighted(g *oracle.Graph[float64], w float64) *oracle.Graph[float64] {
	h := g.Clone()
	h.Arcs[0].W = w
	return h
}

func TestErrors(t *testing.T) {
	env := testfw.Begin(t)
	ls := oracle.LoadStore(t, env, oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 8}))
	g := ls.Graph
	line := &oracle.Graph[float64]{N: 3, Target: 2, Arcs: []oracle.Arc[float64]{{From: 0, To: 1, W: 1}, {From: 1, To: 2, W: 1}}}
	bad := map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)}
	for _, e := range sourceEntries() {
		onCSR := &oracle.Errors{Name: e.name + "'s CSR entry point", Ctx: func(ctx context.Context) error {
			_, err := e.onCSR(ctx, g.CSR(t), g.Source, g.Target, 5)
			return err
		}}
		onSource := &oracle.Errors{
			Name: e.name,
			Ctx: func(ctx context.Context) error {
				_, err := e.run(ctx, ls.CursorSource(t).Source, g.Source, g.Target, 5, oracle.NewAccount(t, 0))
				return err
			},
			Budget: func(ctx context.Context, b account) error {
				_, err := e.run(ctx, ls.CursorSource(t).Source, g.Source, g.Target, 5, b)
				return err
			},
			Revoked: func(ctx context.Context) error {
				_, err := e.run(ctx, revokedSource(t, ls), g.Source, g.Target, 5, oracle.NewAccount(t, 0))
				return err
			},
		}
		refuse := func(name string, w float64, want error) {
			c := weighted(line, w).CSR(t)
			onCSR.Refused = append(onCSR.Refused, oracle.Refusal{Name: name, Want: want, Run: func() error {
				got, err := e.onCSR(context.Background(), c, 0, 2, 2)
				if got != nil {
					return errors.New("an answer came with the refusal")
				}
				return err
			}})
			onSource.Refused = append(onSource.Refused, oracle.Refusal{Name: name, Want: want, Run: func() error {
				_, err := e.run(context.Background(), search.NewCSRSource(c, nil), 0, 2, 2, oracle.NewAccount(t, 0))
				return err
			}})
		}
		for name, w := range bad {
			refuse(name, w, search.ErrInvalidInput)
		}
		if e.name == "YenKShortestSource" { // the enumeration documents no check of the sign
			refuse("negative weight", -1, search.ErrNegativeWeight)
			if got := search.YenKShortest(weighted(line, -1).CSR(t), 0, 2, 2); len(got) > 0 {
				t.Errorf("YenKShortest with a negative weight: %d paths, want none", len(got))
			}
		}
		for _, contract := range []*oracle.Errors{onCSR, onSource} {
			t.Run(contract.Name, func(t *testing.T) { testfw.Begin(t); contract.Check(t) })
		}
	}
}

// revokedSource is a cursor source over ls whose snapshot is revoked.
func revokedSource(t *testing.T, ls *oracle.LoadedStore[float64]) source {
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

// TestCancellation checks that a cancelled enumeration returns the paths found
// before, that Yen's algorithm polls at every round and spur search, and that
// the enumeration stops within its documented 4096 pops.
func TestCancellation(t *testing.T) {
	testfw.Begin(t)
	steps := oracle.GranularityOf("kshortest-loopless").Steps
	g := diamonds(16, 0) // 2^16 dead ends after the direct route
	c := g.CSR(t)
	for at := 1; at <= 4; at++ {
		ctx := oracle.NewPollContext(at) // on entry, before the first pop, then every 4096
		got, err := search.KShortestPathsLooplessCtx(ctx, c, 0, g.Target, 2)
		want := 1
		if at <= 2 {
			want = 0
		}
		if !errors.Is(err, context.Canceled) || len(got) != want {
			t.Errorf("cancelled at poll %d: %d paths, error %v, want %d and context.Canceled", at, len(got), err, want)
		}
	}
	oracle.CheckPolls(t, (1<<16)/steps, func(ctx context.Context) error {
		_, err := search.KShortestPathsLooplessCtx(ctx, c, 0, g.Target, 2)
		return err
	})
	oracle.CheckSourceCancel(t, func() search.AdjacencySource[int64] { return search.NewCSRSource(c, nil) }, 50, steps,
		func(ctx context.Context, s search.AdjacencySource[int64]) error {
			_, err := search.KShortestPathsLooplessSource(ctx, s, 0, g.Target, 2, search.KShortestPathsLooplessOpts{}, oracle.NewAccount(t, 0))
			return err
		})

	// Three parallel two-arc routes: the first search, then per round one poll
	// and one per spur search (two spurs).
	fan := &oracle.Graph[int64]{N: 5, Target: 4}
	for v := graph.NodeID(1); v <= 3; v++ {
		fan.Arcs = append(fan.Arcs, oracle.Arc[int64]{From: 0, To: v, W: int64(v)}, oracle.Arc[int64]{From: v, To: 4, W: 1})
	}
	fc := fan.CSR(t)
	oracle.CheckPolls(t, 1+2*(1+2), func(ctx context.Context) error {
		_, err := search.YenKShortestCtx(ctx, fc, 0, 4, 3)
		return err
	})
}
