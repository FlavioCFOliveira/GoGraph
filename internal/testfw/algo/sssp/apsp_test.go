package sssp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// apspEntry is an all-pairs entry point.
type apspEntry[W oracle.Weight] struct {
	name string
	run  func(ctx context.Context, c *csr.CSR[W]) (*search.APSP[W], error)
	// bare entry points return nil without an error where their Ctx form fails.
	bare bool
}

func signedEntries[W oracle.Weight]() []apspEntry[W] {
	return []apspEntry[W]{
		{name: "FloydWarshallCtx", run: search.FloydWarshallCtx[W]},
		{name: "FloydWarshall", bare: true, run: func(_ context.Context, c *csr.CSR[W]) (*search.APSP[W], error) {
			return search.FloydWarshall(c), nil
		}},
		{name: "FloydWarshallParallel", bare: true, run: func(_ context.Context, c *csr.CSR[W]) (*search.APSP[W], error) {
			return search.FloydWarshallParallel(c, 2), nil
		}},
		{name: "FloydWarshallParallelCtx", run: func(ctx context.Context, c *csr.CSR[W]) (*search.APSP[W], error) {
			return search.FloydWarshallParallelCtx(ctx, c, 3)
		}},
		{name: "JohnsonAPSPCtx", run: search.JohnsonAPSPCtx[W]},
		{name: "JohnsonAPSP", run: func(_ context.Context, c *csr.CSR[W]) (*search.APSP[W], error) { return search.JohnsonAPSP(c) }},
		{name: "JohnsonAPSPParallel", run: func(_ context.Context, c *csr.CSR[W]) (*search.APSP[W], error) {
			return search.JohnsonAPSPParallel(c, 3)
		}},
		{name: "JohnsonAPSPParallelCtx", run: func(ctx context.Context, c *csr.CSR[W]) (*search.APSP[W], error) {
			return search.JohnsonAPSPParallelCtx(ctx, c, 0)
		}},
	}
}

func dijkstraEntries[W oracle.Weight]() []apspEntry[W] {
	return []apspEntry[W]{
		{name: "DijkstraAPSPCtx", run: search.DijkstraAPSPCtx[W]},
		{name: "DijkstraAPSP", run: func(_ context.Context, c *csr.CSR[W]) (*search.APSP[W], error) { return search.DijkstraAPSP(c) }},
	}
}

// refused requires an entry point to have failed with want and returned no
// matrix.
func refused[W oracle.Weight](e apspEntry[W], m *search.APSP[W], err, want error) error {
	if m != nil || (e.bare && err != nil) || (!e.bare && !errors.Is(err, want)) {
		return fmt.Errorf("matrix returned: %t, error %w, want none and %w", m != nil, orNone(err), want)
	}
	return nil
}

// judgeMatrix requires the reference matrix, the certificate of every row, and
// the live count as dimension.
func judgeMatrix[W oracle.Weight](g *oracle.Graph[W], ref *oracle.Matrix[W], m *search.APSP[W], err error) error {
	if err != nil || m == nil {
		return fmt.Errorf("matrix returned: %t, error %w", m != nil, orNone(err))
	}
	if m.N() != g.LiveCount() {
		return fmt.Errorf("dimension %d, want the live count %d", m.N(), g.LiveCount())
	}
	return errors.Join(oracle.SameMatrix(ref, m.At), oracle.CheckAPSP(g, m.At))
}

func TestAllPairs(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){
		"int64": allPairs[int64], "float64": allPairs[float64], "uint32": allPairs[uint32],
		"int32": allPairs[int32], "float32": allPairs[float32],
	})
}

func allPairs[W oracle.Weight](t *testing.T) {
	eachGraph(t, oracle.Domains[W](oracle.DomainOvf, oracle.DomainNonFinite), 2, 24, func(t *testing.T, _ *testfw.Env, g *oracle.Graph[W]) int {
		c := g.CSR(t)
		ref, ok := oracle.AllPairsBellmanFord(g)
		var zero W
		negative := false
		for _, a := range g.Arcs {
			negative = negative || a.W < zero
		}
		for _, e := range signedEntries[W]() {
			m, err := e.run(t.Context(), c)
			if ok {
				err = judgeMatrix(g, ref, m, err)
			} else {
				err = refused(e, m, err, search.ErrNegativeCycle)
			}
			if err != nil {
				t.Errorf("%s: %v", e.name, err)
			}
		}
		for _, e := range dijkstraEntries[W]() {
			m, err := e.run(t.Context(), c)
			if negative {
				err = refused(e, m, err, search.ErrNegativeEdgeAPSP)
			} else {
				err = judgeMatrix(g, ref, m, err)
			}
			if err != nil {
				t.Errorf("%s: %v", e.name, err)
			}
		}
		return len(signedEntries[W]()) + len(dijkstraEntries[W]())
	})
}

// TestUnreachableNegativeCycle adds a negative cycle in another component:
// Bellman–Ford from the original source is unchanged, the all-pairs algorithms
// fail.
func TestUnreachableNegativeCycle(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.NonNegativeDomains[int64](oracle.DomainEmpty), 2, 24, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		cycle := &oracle.Graph[int64]{N: 3, Arcs: []arc{{From: 0, To: 1, W: 4}, {From: 1, To: 2, W: -3}, {From: 2, To: 0, W: -2}}}
		h := g.Union(cycle)
		before, err := search.BellmanFord(g.CSR(t), g.Source)
		if err != nil {
			t.Fatal(err)
		}
		c := h.CSR(t)
		after, err := search.BellmanFord(c, g.Source)
		if err != nil {
			t.Fatalf("Bellman–Ford reports a cycle it cannot reach: %v", err)
		}
		if err := oracle.Identical(read(before, h.N), read(after, h.N)); err != nil {
			t.Error(err)
		}
		if _, err := search.BellmanFord(c, graph.NodeID(g.N+env.Rand().IntN(3))); !errors.Is(err, search.ErrNegativeCycle) {
			t.Errorf("Bellman–Ford from the cycle: error %v, want ErrNegativeCycle", err)
		}
		for _, e := range signedEntries[int64]() {
			m, err := e.run(t.Context(), c)
			if err := refused(e, m, err, search.ErrNegativeCycle); err != nil {
				t.Errorf("%s: %v", e.name, err)
			}
		}
		return 2 + len(signedEntries[int64]())
	})
}

// TestAllPairsParallel compares every worker count with the serial algorithm,
// above the 128 live nodes from which Floyd–Warshall runs its workers.
func TestAllPairsParallel(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){"int64": parallel[int64], "float64": parallel[float64]})
}

func parallel[W oracle.Weight](t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	// Random potentials give signed weights without a negative cycle.
	g := oracle.Generate[W](r, oracle.DomainCyc, oracle.Spec{N: 140, AvgDegree: 3})
	p := make([]W, g.N)
	for v := range p {
		p[v] = W(r.IntN(1000))
	}
	g = g.Reweight(p)
	c := g.CSR(t)
	ref, ok := oracle.FloydWarshall(g)
	if !ok || g.LiveCount() < 128 {
		t.Fatalf("unsuitable input: negative cycle %t, %d live ids", !ok, g.LiveCount())
	}
	for name, e := range map[string]struct {
		serial func(ctx context.Context, c *csr.CSR[W]) (*search.APSP[W], error)
		run    func(ctx context.Context, c *csr.CSR[W], workers int) (*search.APSP[W], error)
	}{
		"FloydWarshallParallelCtx": {search.FloydWarshallCtx[W], search.FloydWarshallParallelCtx[W]},
		"JohnsonAPSPParallelCtx":   {search.JohnsonAPSPCtx[W], search.JohnsonAPSPParallelCtx[W]},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := e.serial(t.Context(), c)
			if err := judgeMatrix(g, ref, m, err); err != nil {
				t.Fatalf("serial: %v", err)
			}
			oracle.DuelParallel(t, oracle.Variant[*search.APSP[W]]{
				Name: "the serial algorithm", Run: func(context.Context) (*search.APSP[W], error) { return m, nil },
			}, g.LiveCount(), func(nw int) (*search.APSP[W], error) { return e.run(t.Context(), c, nw) }, nil)
		})
	}
}

// TestJohnsonRounding compares Johnson's algorithm on real weights, signed by
// potentials, with Floyd–Warshall. Each side is within the per-cell bound of
// the exact distance: at most n−1 arcs of at most the largest magnitude, and the
// two potentials.
func TestJohnsonRounding(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, inexact := 0, 0
	for range testfw.AtLeast(r, 20) {
		g := oracle.Generate[float64](r, oracle.DomainCyc, oracle.Spec{N: testfw.IntBetween(r, 5, 24), Weights: oracle.WeightReal})
		p := make([]float64, g.N)
		for v := range p {
			p[v] = 1000 * r.Float64()
		}
		// An extra 1 per arc keeps every cycle clear of a rounded zero.
		g = g.MapWeights(func(a oracle.Arc[float64]) float64 { return a.W + 1 }).Reweight(p)
		ref, ok := oracle.FloydWarshall(g)
		if !ok {
			t.Fatalf("negative cycle in %v", g)
		}
		got, err := search.JohnsonAPSP(g.CSR(t))
		if err != nil {
			t.Fatal(err)
		}
		heaviest, potential := 0.0, make([]float64, g.N)
		for _, a := range g.Arcs {
			heaviest = max(heaviest, math.Abs(a.W))
		}
		for v := range potential {
			for u := range g.N {
				d, _ := ref.At(graph.NodeID(u), graph.NodeID(v))
				potential[v] = min(potential[v], d)
			}
		}
		k := g.N - 1
		for u := range g.N {
			for v := range g.N {
				want, _ := ref.At(graph.NodeID(u), graph.NodeID(v))
				d, found := got.At(graph.NodeID(u), graph.NodeID(v))
				tol := 2 * oracle.JohnsonCellTol(k, float64(k)*heaviest, potential[u], potential[v])
				if !found || math.Abs(d-want) > tol {
					t.Errorf("d(%d, %d) = %v (%t), want %v within %g", u, v, d, found, want, tol)
				}
				compared++
				if d != want {
					inexact++
				}
			}
		}
	}
	if inexact == 0 {
		t.Error("no distance was rounded: the weights are exact and the tolerance untested")
	}
	t.Logf("%d distances compared, %d differ within the tolerance", compared, inexact)
}
