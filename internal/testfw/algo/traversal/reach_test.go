package traversal

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// judgeTopo requires a topological order of an acyclic graph and ErrCycle with
// no order otherwise.
func judgeTopo(g *oracle.Graph[int64], order []graph.NodeID, err error) error {
	if !oracle.IsAcyclic(g) {
		if !errors.Is(err, search.ErrCycle) || order != nil {
			return fmt.Errorf("cyclic graph: order %v, error %w, want ErrCycle", order, orNone(err))
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("acyclic graph: %w", err)
	}
	return oracle.CheckTopologicalOrder(g, order)
}

func TestTopologicalSort(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 6, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		wide, _ := g.Interleave(env.Rand(), 2, 3)
		inputs := []*oracle.Graph[int64]{g, wide, g.Relabel(oracle.RandomPerm(env.Rand(), g.N))}
		if n := len(g.Arcs); n > 0 { // one self-loop is a cycle
			at := g.Arcs[env.Rand().IntN(n)].From
			inputs = append(inputs, g.WithArcs(oracle.Arc[int64]{From: at, To: at}))
		}
		for _, h := range inputs {
			c := h.CSR(t)
			order, err := search.TopologicalSort(c)
			if verr := judgeTopo(h, order, err); verr != nil {
				t.Error(verr)
			}
			again, ctxErr := search.TopologicalSortCtx(t.Context(), c)
			if verr := judgeTopo(h, again, ctxErr); verr != nil {
				t.Errorf("Ctx: %v", verr)
			}
			if verr := oracle.Identical(order, again); verr != nil {
				t.Errorf("TopologicalSortCtx against TopologicalSort: %v", verr)
			}
		}
		return 2 * len(inputs)
	})
}

func TestTarjanSCC(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 6, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		wide, _ := g.Interleave(env.Rand(), 2, 3)
		inputs := []*oracle.Graph[int64]{g, wide, g.Relabel(oracle.RandomPerm(env.Rand(), g.N))}
		for _, h := range inputs {
			c := h.CSR(t)
			got := search.TarjanSCC(c)
			if err := errors.Join(oracle.CheckSCC(h, got), oracle.SameClasses(oracle.SCC(h), got)); err != nil {
				t.Error(err)
			}
			again, err := search.TarjanSCCCtx(t.Context(), c)
			if err := errors.Join(err, oracle.Identical(got, again)); err != nil {
				t.Errorf("TarjanSCCCtx against TarjanSCC: %v", err)
			}
			if err := oracle.SameClasses(got, search.TarjanSCC(c.BuildReverse())); err != nil {
				t.Errorf("reversed graph: %v", err)
			}
		}
		return 3 * len(inputs)
	})
}

// components is the result of the WCC entry points.
type components struct {
	Labels []int
	K      int
}

func wrapWCC(labels []int, k int, err error) (components, error) { return components{labels, k}, err }

func judgeWCC(g *oracle.Graph[int64], got components) error {
	labels, k := oracle.WCC(g)
	return errors.Join(oracle.CheckWCC(g, got.Labels, got.K), oracle.Identical(components{labels, k}, got))
}

func TestWCC(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 6, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		wide, _ := g.Interleave(env.Rand(), 2, 3)
		inputs := []*oracle.Graph[int64]{g, wide, g.Relabel(oracle.RandomPerm(env.Rand(), g.N))}
		for _, h := range inputs {
			c := h.CSR(t)
			got, err := wrapWCC(search.WCC(c))
			if err := errors.Join(err, judgeWCC(h, got)); err != nil {
				t.Error(err)
			}
			for name, run := range map[string]func() (components, error){
				"WCCCtx":            func() (components, error) { return wrapWCC(search.WCCCtx(t.Context(), c)) },
				"WCCParallel":       func() (components, error) { return wrapWCC(search.WCCParallel(c, 3)) },
				"WCCParallelCtx":    func() (components, error) { return wrapWCC(search.WCCParallelCtx(t.Context(), c, 0)) },
				"reversed graph":    func() (components, error) { return wrapWCC(search.WCC(c.BuildReverse())) },
				"symmetric closure": func() (components, error) { return wrapWCC(search.WCC(c.BuildSymmetric())) },
			} {
				other, err := run()
				if err := errors.Join(err, oracle.Identical(got, other)); err != nil {
					t.Errorf("%s against WCC: %v", name, err)
				}
			}
		}
		return 6 * len(inputs)
	})
}

// TestWCCParallelMerge covers the sharded path, which needs 65536 arcs and at
// least four arcs per live node for two workers. Each component is a sparse
// tree over random ids with every arc repeated, so no shard of the arc list
// connects a component by itself and the merge of the shards decides.
func TestWCCParallelMerge(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const trees, size, copies = 4, 500, 40
	g := &oracle.Graph[int64]{}
	for range trees {
		g = g.Union(oracle.Generate[int64](r, oracle.DomainSparse, oracle.Spec{N: size}))
	}
	g, _ = g.Relabel(oracle.RandomPerm(r, g.N)).Duplicate(copies).Interleave(r, 5, 5)
	if len(g.Arcs) < 1<<16 {
		t.Fatalf("%d arcs run the serial path", len(g.Arcs))
	}
	c := g.CSR(t)
	base, err := wrapWCC(search.WCC(c))
	if err := errors.Join(err, judgeWCC(g, base)); err != nil {
		t.Fatal(err)
	}
	if base.K != trees {
		t.Fatalf("%d components, want %d", base.K, trees)
	}
	oracle.DuelParallel(t, oracle.Variant[components]{Name: "WCCCtx", Run: func(ctx context.Context) (components, error) {
		return wrapWCC(search.WCCCtx(ctx, c))
	}}, 8, func(nw int) (components, error) { return wrapWCC(search.WCCParallelCtx(t.Context(), c, nw)) }, nil)
}

func TestTransitiveClosure(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 3, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		// More than 64 live ids need a second word per row.
		wide, _ := g.Union(oracle.Generate[int64](env.Rand(), oracle.DomainDAG, oracle.Spec{N: 20})).Interleave(env.Rand(), 2, 3)
		compared := 0
		for _, h := range []*oracle.Graph[int64]{g, wide} {
			c := h.CSR(t)
			got := search.TransitiveClosure(c)
			if err := oracle.CheckClosure(h, got.Reachable); err != nil {
				t.Error(err)
			}
			again, err := search.TransitiveClosureCtx(t.Context(), c)
			if err := errors.Join(err, oracle.Identical(got, again)); err != nil {
				t.Errorf("TransitiveClosureCtx against TransitiveClosure: %v", err)
			}
			rev := search.TransitiveClosure(c.BuildReverse())
			for u := range graph.NodeID(h.N) {
				for v := range graph.NodeID(h.N) {
					if got.Reachable(u, v) != rev.Reachable(v, u) {
						t.Errorf("reversal does not transpose the pair %d, %d", u, v)
					}
				}
			}
			compared += h.N*h.N + 1
		}
		return compared
	})
}

// TestDetectors feeds this package's judges two broken algorithms: a search that
// overlooks an arc, and a component labelling that misses one merge.
func TestDetectors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()

	g := oracle.Generate[int64](r, oracle.DomainCyc, oracle.Spec{N: 12})
	var good, bad []oracle.Visit
	for i := range g.Arcs {
		h := g.WithoutArc(i)
		if oracle.Identical(oracle.Hops(g, g.Source), oracle.Hops(h, g.Source)) != nil {
			good, _ = record(bfsWalks(g.CSR(t), g.Source)[0])
			bad, _ = record(bfsWalks(h.CSR(t), g.Source)[0])
			break
		}
	}
	if len(good) == 0 {
		t.Fatal("no arc of the graph decides a distance")
	}
	if err := judgeBFS(g, g.Source, good); err != nil {
		t.Errorf("a correct search is rejected: %v", err)
	}
	if oracle.CheckBFS(g, g.Source, bad) == nil || judgeBFS(g, g.Source, bad) == nil {
		t.Error("a search that overlooks an arc is accepted")
	}

	g = oracle.Generate[int64](r, oracle.DomainSparse, oracle.Spec{N: 12}).Duplicate(2)
	for i := 0; i < len(g.Arcs); i += 2 {
		// Every arc of a tree joins two components; its copy keeps both ends live
		// only when they have other arcs.
		h := g.WithoutArc(i).WithoutArc(i)
		if h.LiveCount() != g.LiveCount() {
			continue
		}
		missed, err := wrapWCC(search.WCC(h.CSR(t)))
		if err != nil {
			t.Fatal(err)
		}
		if oracle.CheckWCC(g, missed.Labels, missed.K) == nil || judgeWCC(g, missed) == nil {
			t.Error("a labelling that misses a merge is accepted")
		}
		return
	}
	// A star has no inner arc: split its labelling by hand.
	labels, k := oracle.WCC(g)
	labels[len(labels)-1] = k
	if judgeWCC(g, components{labels, k + 1}) == nil {
		t.Error("a labelling that misses a merge is accepted")
	}
}
