package kshortest

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// limit bounds the paths the reference enumerates per pair of endpoints.
const limit = 20_000

// entry is a k-shortest-paths entry point over a CSR.
type entry[W oracle.Weight] struct {
	name string
	run  func(ctx context.Context, c *csr.CSR[W], src, dst graph.NodeID, k int) ([]search.YenPath[W], error)
}

// bare adapts an entry point without a context.
func bare[W oracle.Weight](run func(c *csr.CSR[W], src, dst graph.NodeID, k int) []search.YenPath[W],
) func(ctx context.Context, c *csr.CSR[W], src, dst graph.NodeID, k int) ([]search.YenPath[W], error) {
	return func(_ context.Context, c *csr.CSR[W], src, dst graph.NodeID, k int) ([]search.YenPath[W], error) {
		return run(c, src, dst, k), nil
	}
}

func yenEntries[W oracle.Weight]() []entry[W] {
	return []entry[W]{{"YenKShortestCtx", search.YenKShortestCtx[W]}, {"YenKShortest", bare(search.YenKShortest[W])}}
}

func looplessEntries[W oracle.Weight]() []entry[W] {
	return []entry[W]{
		{"KShortestPathsLooplessCtx", search.KShortestPathsLooplessCtx[W]},
		{"KShortestPathsLoopless", bare(search.KShortestPathsLoopless[W])}, //nolint:staticcheck // the deprecated entry point is under test
		{"KShortestPathsLooplessCtxWithOpts", func(ctx context.Context, c *csr.CSR[W], src, dst graph.NodeID, k int) ([]search.YenPath[W], error) {
			return search.KShortestPathsLooplessCtxWithOpts(ctx, c, src, dst, k, search.KShortestPathsLooplessOpts{})
		}},
		{"EppsteinKShortest", bare(search.EppsteinKShortest[W])}, //nolint:staticcheck // the deprecated alias is under test
		{"EppsteinKShortestCtx", search.EppsteinKShortestCtx[W]}, //nolint:staticcheck // the deprecated alias is under test
	}
}

// paths converts an answer to the reference's form, without arcs.
func paths[W oracle.Weight](got []search.YenPath[W]) []oracle.Path[W] {
	out := make([]oracle.Path[W], len(got))
	for i, p := range got {
		out[i] = oracle.Path[W]{Nodes: p.Nodes, Cost: p.Cost}
	}
	return out
}

func costs[W oracle.Weight](got []search.YenPath[W]) []W { return oracle.Costs(paths(got), len(got)) }

// judge requires the k cheapest of all, or all when fewer exist.
func judge[W oracle.Weight](all []oracle.Path[W], k int, got []search.YenPath[W], err error) error {
	if err != nil {
		return err
	}
	return oracle.CheckKPaths(all, k, paths(got))
}

// pairs returns the suggested endpoints, equal ones and two random pairs.
func pairs[W oracle.Weight](r *rand.Rand, g *oracle.Graph[W]) [][2]graph.NodeID {
	if g.N == 0 {
		return nil
	}
	id := func() graph.NodeID { return graph.NodeID(r.IntN(g.N)) }
	return [][2]graph.NodeID{{g.Source, g.Target}, {g.Target, g.Source}, {g.Source, g.Source}, {id(), id()}}
}

// checkEntries judges every entry point for every k and duels it with the
// first; it returns the number of answers compared. A pair with too many paths
// to enumerate is not compared.
func checkEntries[W oracle.Weight](t *testing.T, r *rand.Rand, g, ref *oracle.Graph[W], entries []entry[W]) int {
	t.Helper()
	c, compared := g.CSR(t), 0
	for _, p := range pairs(r, g) {
		all, complete := oracle.SimplePaths(ref, p[0], p[1], limit)
		if !complete {
			continue
		}
		for _, k := range []int{-1, 0, 1, 2, 5, 20} {
			var first []search.YenPath[W]
			for i, e := range entries {
				got, err := e.run(t.Context(), c, p[0], p[1], k)
				if err := judge(all, k, got, err); err != nil {
					t.Errorf("%s, %d→%d, k=%d: %v", e.name, p[0], p[1], k, err)
				}
				if i == 0 {
					first = got
				} else if err := oracle.Identical(first, got); err != nil {
					t.Errorf("%s against %s, %d→%d, k=%d: %v", e.name, entries[0].name, p[0], p[1], k, err)
				}
				compared++
			}
		}
	}
	return compared
}

// domains are the inputs of both algorithms: every non-negative domain. The
// empty graph has no endpoint; TestOutOfRange covers it.
func domains[W oracle.Weight]() []oracle.Domain {
	return oracle.NonNegativeDomains[W](oracle.DomainEmpty)
}

func TestYen(t *testing.T) {
	testfw.Begin(t)
	t.Run("int64", yen[int64])
	t.Run("float64", yen[float64])
	t.Run("uint32", yen[uint32])
}

func yen[W oracle.Weight](t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, domains[W](), 5, 8, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		return checkEntries(t, env.Rand(), g, g.MinCollapse(), yenEntries[W]())
	})
}

func TestLoopless(t *testing.T) {
	testfw.Begin(t)
	t.Run("int64", loopless[int64])
	t.Run("float64", loopless[float64])
	t.Run("uint32", loopless[uint32])
}

func loopless[W oracle.Weight](t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, domains[W](), 5, 8, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		return checkEntries(t, env.Rand(), g, g, looplessEntries[W]())
	})
}

// TestMetamorphic checks relations between answers on a graph and on a
// transformed one, and between the two algorithms.
func TestMetamorphic(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, domains[float64](), 6, 9, func(t *testing.T, env *testfw.Env, g *oracle.Graph[float64]) int {
		r, compared := env.Rand(), 0
		src, dst := g.Source, g.Target
		yen := func(h *oracle.Graph[float64], k int) []float64 {
			got, err := search.YenKShortestCtx(t.Context(), h.CSR(t), src, dst, k)
			if err != nil {
				t.Error(err)
			}
			return costs(got)
		}
		loopless := func(h *oracle.Graph[float64], k int) []float64 {
			got, err := search.KShortestPathsLooplessCtx(t.Context(), h.CSR(t), src, dst, k)
			if err != nil {
				t.Error(err)
			}
			return costs(got)
		}
		same := func(law string, want, got []float64) {
			if !slices.Equal(want, got) {
				t.Errorf("%s: costs %v, want %v", law, got, want)
			}
			compared++
		}
		for name, run := range map[string]func(*oracle.Graph[float64], int) []float64{"Yen": yen, "loopless": loopless} {
			k := testfw.IntBetween(r, 1, 6)
			short, long := run(g, k), run(g, k+1)
			same(name+": a prefix of k+1", long[:min(k, len(long))], short)
			for i := range short {
				short[i] *= 4
			}
			same(name+": scaling by 4", short, run(g.MapWeights(func(a oracle.Arc[float64]) float64 { return 4 * a.W }), k))
		}
		same("both algorithms without parallel arcs", yen(g, 6), loopless(g.MinCollapse(), 6))
		if len(g.Arcs) == 0 {
			return compared
		}
		a := g.Arcs[r.IntN(len(g.Arcs))]
		heavier := a
		heavier.W += float64(r.IntN(3)) // 0 is an equal copy
		same("Yen: a parallel arc that is not cheaper", yen(g, 6), yen(g.WithArcs(heavier), 6))
		return compared
	})
}

// TestParallelArcsAreRoutes requires the enumeration to return one more path per
// copy of an arc, and Yen's algorithm none.
func TestParallelArcsAreRoutes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 20) {
		// A path graph 0→1→…→n−1 has one route; copies of its arcs multiply.
		n := testfw.IntBetween(r, 2, 6)
		g := &oracle.Graph[int64]{N: n}
		routes := 1
		for u := range n - 1 {
			copies := testfw.IntBetween(r, 1, 3)
			routes *= copies
			for range copies {
				g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: graph.NodeID(u), To: graph.NodeID(u + 1), W: int64(r.IntN(9))})
			}
		}
		c, dst := g.CSR(t), graph.NodeID(n-1)
		many, err := search.KShortestPathsLooplessCtx(t.Context(), c, 0, dst, 1000)
		if err != nil || len(many) != routes {
			t.Errorf("%d routes (error %v), want %d in %v", len(many), err, routes, g)
		}
		one, err := search.YenKShortestCtx(t.Context(), c, 0, dst, 1000)
		if err != nil || len(one) != 1 {
			t.Errorf("Yen returns %d paths (error %v), want 1 in %v", len(one), err, g)
		}
	}
}

func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "yen")
	for _, f := range files {
		t.Run(f.ID(), func(t *testing.T) {
			testfw.Begin(t)
			g := f.Graph(t)
			k, want := f.Params.Int(t, "k"), f.Values.Floats(t, "costs")
			got, err := search.YenKShortestCtx(t.Context(), g.CSR(t), g.Source, g.Target, k)
			if err != nil || !slices.Equal(want, costs(got)) {
				t.Errorf("Yen: costs %v (error %v), want %v", costs(got), err, want)
			}
			// On the collapsed graph arc-distinct and node-simple paths coincide.
			got, err = search.KShortestPathsLooplessCtx(t.Context(), g.MinCollapse().CSR(t), g.Source, g.Target, k)
			if err != nil || !slices.Equal(want, costs(got)) {
				t.Errorf("loopless: costs %v (error %v), want %v", costs(got), err, want)
			}
		})
	}
	t.Logf("%d goldens compared", len(files))
}

// TestOutOfRange requires no path, no error and no panic for endpoints outside
// the id space, the empty graph included.
func TestOutOfRange(t *testing.T) {
	env := testfw.Begin(t)
	g := oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 6})
	inputs := []struct {
		name     string
		g        *oracle.Graph[int64]
		src, dst graph.NodeID
	}{
		{"source", g, 6, 0}, {"both", g, 9, 9}, {"target", g, 0, 6}, {"empty graph", &oracle.Graph[int64]{}, 0, 0},
	}
	for _, e := range append(looplessEntries[int64](), yenEntries[int64]()...) {
		for _, in := range inputs {
			t.Run(e.name+"/"+in.name, func(t *testing.T) {
				testfw.Begin(t)
				if strings.HasPrefix(e.name, "Yen") && in.dst >= graph.NodeID(in.g.N) {
					testfw.AwaitsFix(t, "rmp #3812: YenKShortest and YenKShortestCtx panic on a target outside the id space")
				}
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("panic: %v", p)
					}
				}()
				if got, err := e.run(t.Context(), in.g.CSR(t), in.src, in.dst, 3); len(got) > 0 || err != nil {
					t.Errorf("%d paths, error %v, want none", len(got), err)
				}
			})
		}
	}
}

// TestDetectors feeds the judge a Yen's algorithm that returns its paths in the
// wrong order of cost, one that repeats a path and one that stops early.
func TestDetectors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range 100 {
		// The domain's cycle can repeat a random arc, and Yen's algorithm
		// collapses parallel arcs.
		g := oracle.Generate[int64](r, oracle.DomainCyc, oracle.Spec{N: 7, AvgDegree: 2.5}).MinCollapse()
		all, complete := oracle.SimplePaths(g, g.Source, g.Target, limit)
		if !complete || len(all) < 3 || all[0].Cost == all[1].Cost {
			continue
		}
		got, err := search.YenKShortestCtx(t.Context(), g.CSR(t), g.Source, g.Target, 3)
		if err := judge(all, 3, got, err); err != nil {
			t.Fatalf("a correct answer is rejected: %v", err)
		}
		swapped := slices.Clone(got)
		swapped[0], swapped[1] = swapped[1], swapped[0]
		repeated := slices.Clone(got)
		repeated[1] = repeated[0]
		for name, broken := range map[string][]search.YenPath[int64]{"swapped": swapped, "repeated": repeated, "short": got[:2]} {
			if judge(all, 3, broken, nil) == nil {
				t.Errorf("the %s answer is accepted", name)
			}
		}
		return
	}
	t.Fatal("no input with three paths of different cost")
}

// diamonds returns a chain of depth diamonds, whose 2^depth routes all cost
// 2·depth and end in a dead end, plus an arc from 0 to the target at cost
// direct.
func diamonds(depth int, direct int64) *oracle.Graph[int64] {
	g := &oracle.Graph[int64]{N: 3*depth + 2}
	at := func(i int) graph.NodeID { return graph.NodeID(i) }
	for d := range depth {
		top := 3 * d
		for side := 1; side <= 2; side++ {
			g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: at(top), To: at(top + side), W: 1}, oracle.Arc[int64]{From: at(top + side), To: at(top + 3), W: 1})
		}
	}
	g.Target = at(g.N - 1)
	g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: 0, To: g.Target, W: direct})
	return g
}

// TestBudgets bounds the enumeration by pops and by queue bytes: an answer cut
// short is a prefix of the full one and comes with ErrResourceBudgetExceeded.
func TestBudgets(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	cut, partial, finished := 0, 0, 0
	for range testfw.AtLeast(r, 60) {
		g := oracle.Generate[int64](r, testfw.Pick(r, []oracle.Domain{oracle.DomainCyc, oracle.DomainPar, oracle.DomainTies}), oracle.Spec{N: 7})
		all, complete := oracle.SimplePaths(g, g.Source, g.Target, limit)
		if !complete {
			continue
		}
		c := g.CSR(t)
		for _, opts := range []search.KShortestPathsLooplessOpts{
			{MaxPops: testfw.IntBetween(r, 1, 200)}, {MaxQueueBytes: int64(testfw.IntBetween(r, 8, 4000))},
		} {
			const k = 20
			got, err := search.KShortestPathsLooplessCtxWithOpts(t.Context(), c, g.Source, g.Target, k, opts)
			if err == nil {
				err = judge(all, k, got, nil)
				finished++
			} else if errors.Is(err, search.ErrResourceBudgetExceeded) {
				err = oracle.CheckKPathsPrefix(all, paths(got))
				cut++
				if len(got) > 0 {
					partial++
				}
			}
			if err != nil {
				t.Errorf("%+v: %v on %v", opts, err, g)
			}
		}
	}
	if cut == 0 || partial == 0 || finished == 0 {
		t.Errorf("%d runs cut short, %d with a partial answer, %d finished: every outcome must occur", cut, partial, finished)
	}
	t.Logf("%d runs cut short, %d with a partial answer, %d finished", cut, partial, finished)

	for _, row := range []struct {
		direct int64
		want   int
	}{{0, 1}, {1000, 0}} { // the target before or after the 2^40 dead ends
		g := diamonds(40, row.direct)
		got, err := search.KShortestPathsLooplessCtxWithOpts(t.Context(), g.CSR(t), 0, g.Target, 2, search.KShortestPathsLooplessOpts{MaxPops: 3000})
		if !errors.Is(err, search.ErrResourceBudgetExceeded) || len(got) != row.want {
			t.Errorf("diamond chain, direct arc of cost %d: %d paths, error %v, want %d and ErrResourceBudgetExceeded", row.direct, len(got), err, row.want)
		}
	}
}

// repeats returns an error when a path visits an id twice.
func repeats(nodes []graph.NodeID) error {
	seen := map[graph.NodeID]bool{}
	for _, v := range nodes {
		if seen[v] {
			return fmt.Errorf("path %v repeats %d", nodes, v)
		}
		seen[v] = true
	}
	return nil
}

// TestLargeGraph runs both algorithms beyond the reach of enumeration: paths
// valid, simple, distinct in cost order, the first at the true distance, and
// equal cost vectors on a simple graph.
func TestLargeGraph(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 4) {
		g := oracle.Generate[int64](r, oracle.DomainCyc, oracle.Spec{N: 60, AvgDegree: 2}).MinCollapse()
		c := g.CSR(t)
		got, err := search.YenKShortestCtx(t.Context(), c, g.Source, g.Target, 12)
		if err != nil || len(got) == 0 {
			t.Fatalf("%d paths, error %v", len(got), err)
		}
		ref, _ := oracle.BellmanFord(g, g.Source)
		if d, _ := ref.At(g.Target); got[0].Cost != d {
			t.Errorf("the first path costs %d, the distance is %d", got[0].Cost, d)
		}
		if !slices.IsSorted(costs(got)) {
			t.Errorf("costs not ascending: %v", costs(got))
		}
		distinct := map[string]bool{}
		for _, p := range got {
			if err := errors.Join(repeats(p.Nodes), oracle.CheckPath(g, g.Source, g.Target, p.Nodes, p.Cost)); err != nil {
				t.Error(err)
			}
			distinct[fmt.Sprint(p.Nodes)] = true
		}
		if len(distinct) != len(got) {
			t.Errorf("%d distinct paths of %d", len(distinct), len(got))
		}
		many, err := search.KShortestPathsLooplessCtxWithOpts(t.Context(), c, g.Source, g.Target, 12, search.KShortestPathsLooplessOpts{MaxPops: 200_000})
		if errors.Is(err, search.ErrResourceBudgetExceeded) {
			many = many[:len(many):len(many)] // the prefix is still comparable
		} else if err != nil {
			t.Error(err)
		}
		if want := costs(got); len(many) > len(got) || !slices.Equal(want[:len(many)], costs(many)) {
			t.Errorf("loopless costs %v, Yen's are %v", costs(many), want)
		}
	}
}
