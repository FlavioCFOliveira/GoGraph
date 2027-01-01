package sssp

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// answer is a single-source result in comparable form. Paths[v] is nil for an
// id not found, whose distance is 0.
type answer[W oracle.Weight] struct {
	Dist  []W
	Found []bool
	Paths [][]graph.NodeID
}

// reader is what the result types of the single-source entry points share.
type reader[W oracle.Weight] interface {
	Distance(node graph.NodeID) (W, bool)
	Path(node graph.NodeID) []graph.NodeID
}

func read[W oracle.Weight](d reader[W], n int) answer[W] {
	a := answer[W]{make([]W, n), make([]bool, n), make([][]graph.NodeID, n)}
	for v := range n {
		a.Dist[v], a.Found[v] = d.Distance(graph.NodeID(v))
		a.Paths[v] = d.Path(graph.NodeID(v))
	}
	return a
}

// readArrays is read for the ...Into entry points. A predecessor chain that
// does not reach src within n steps gives an over-long path, which no
// certificate accepts.
func readArrays[W oracle.Weight](src graph.NodeID, dist []W, parent []graph.NodeID, found []bool) answer[W] {
	n := len(dist)
	a := answer[W]{dist, found, make([][]graph.NodeID, n)}
	for v := range n {
		if !found[v] {
			continue
		}
		back := []graph.NodeID{graph.NodeID(v)}
		for u := graph.NodeID(v); u != src && len(back) <= n; {
			u = parent[u]
			back = append(back, u)
		}
		for i, j := 0, len(back)-1; i < j; i, j = i+1, j-1 {
			back[i], back[j] = back[j], back[i]
		}
		a.Paths[v] = back
	}
	return a
}

// judge requires the reference distances and a shortest path to every reached
// id.
func judge[W oracle.Weight](g *oracle.Graph[W], src graph.NodeID, ref *oracle.SSSP[W], a answer[W]) error {
	for v := range graph.NodeID(g.N) {
		want, reached := ref.At(v)
		if a.Found[v] != reached || (reached && a.Dist[v] != want) {
			return fmt.Errorf("id %d: distance %v, found %t; want %v, %t", v, a.Dist[v], a.Found[v], want, reached)
		}
		if !reached {
			if a.Paths[v] != nil || a.Dist[v] != 0 {
				return fmt.Errorf("unreachable id %d: distance %v, path %v", v, a.Dist[v], a.Paths[v])
			}
			continue
		}
		if err := oracle.CheckPath(g, src, v, a.Paths[v], want); err != nil {
			return err
		}
	}
	return nil
}

// refer is the reference answer; a source outside the id space reaches nothing.
func refer[W oracle.Weight](g *oracle.Graph[W], src graph.NodeID) (*oracle.SSSP[W], bool) {
	if src >= graph.NodeID(g.N) {
		return &oracle.SSSP[W]{Source: src, Dist: make([]W, g.N), Reached: make([]bool, g.N)}, true
	}
	return oracle.BellmanFord(g, src)
}

// sources returns every id of a small graph, else the suggested endpoints and a
// random id; and always an id outside the id space.
func sources[W oracle.Weight](r *rand.Rand, g *oracle.Graph[W]) []graph.NodeID {
	out := []graph.NodeID{graph.NodeID(g.N + r.IntN(3))}
	if g.N <= 8 {
		for v := range g.N {
			out = append(out, graph.NodeID(v))
		}
		return out
	}
	return append(out, g.Source, g.Target, graph.NodeID(r.IntN(g.N)))
}

type arrays[W oracle.Weight] = func(dist []W, parent []graph.NodeID, found []bool) (answer[W], error)

type intoFunc[W oracle.Weight] = func(ctx context.Context, c *csr.CSR[W], src graph.NodeID, dist []W, parent []graph.NodeID, found []bool) error

// into binds a ...Into entry point to its input. A failed run returns no
// answer: the buffers then hold no result.
func into[W oracle.Weight](run intoFunc[W], c *csr.CSR[W], src graph.NodeID) arrays[W] {
	n := int(c.MaxNodeID())
	return func(dist []W, parent []graph.NodeID, found []bool) (answer[W], error) {
		if err := run(context.Background(), c, src, dist, parent, found); err != nil {
			return answer[W]{}, err
		}
		return readArrays(src, dist[:n], parent[:n], found[:n]), nil
	}
}

func fresh[W oracle.Weight](name string, run arrays[W], n int) oracle.Variant[answer[W]] {
	return oracle.Variant[answer[W]]{Name: name, Run: func(context.Context) (answer[W], error) {
		return run(make([]W, n), make([]graph.NodeID, n), make([]bool, n))
	}}
}

func distances[W oracle.Weight](name string, n int, run func(ctx context.Context) (*search.Distances[W], error)) oracle.Variant[answer[W]] {
	return oracle.Variant[answer[W]]{Name: name, Run: func(ctx context.Context) (answer[W], error) {
		d, err := run(ctx)
		if err != nil {
			return answer[W]{}, err
		}
		return read(d, n), nil
	}}
}

// checkSingle judges the ...Into entry point against the reference and the
// certificate, and duels the others and the buffer contract with it. A
// reference without distances demands ErrNegativeCycle. It returns the number
// of answers compared.
func checkSingle[W oracle.Weight](t *testing.T, r *rand.Rand, g *oracle.Graph[W], src graph.NodeID,
	run intoFunc[W], variants ...oracle.Variant[answer[W]],
) int {
	t.Helper()
	bound := into(run, g.CSR(t), src)
	dist, parent, found := make([]W, g.N), make([]graph.NodeID, g.N), make([]bool, g.N)
	got, err := bound(dist, parent, found)
	ref, ok := refer(g, src)
	switch {
	case !ok:
		if !errors.Is(err, search.ErrNegativeCycle) {
			t.Errorf("source %d reaches a negative cycle: error %v, want ErrNegativeCycle", src, err)
		}
	case err != nil:
		t.Errorf("source %d: %v", src, err)
	default:
		if err := errors.Join(judge(g, src, ref, got), oracle.CheckSSSP(g, src, dist, parent, found)); err != nil {
			t.Errorf("source %d: %v", src, err)
		}
	}
	base := fresh("Into", bound, g.N)
	for _, v := range variants {
		want, wantErr := base.Run(t.Context())
		other, otherErr := v.Run(t.Context())
		if errors.Is(otherErr, search.ErrNegativeCycle) != errors.Is(wantErr, search.ErrNegativeCycle) || (otherErr == nil) != (wantErr == nil) {
			t.Errorf("%s, source %d: error %v, Into's is %v", v.Name, src, otherErr, wantErr)
		} else if err := oracle.Identical(want, other); err != nil {
			t.Errorf("%s against Into, source %d: %v", v.Name, src, err)
		}
	}
	oracle.DuelBuffers(t, r, g.N, base, bound, nil)
	return 3 + len(variants)
}

// forWeights runs f for the weight types of the battery: the two widths of
// float, signed integers of two widths and an unsigned one.
func forWeights(t *testing.T, f map[string]func(t *testing.T)) {
	t.Helper()
	for name, run := range f {
		t.Run(name, func(t *testing.T) { testfw.Begin(t); run(t) })
	}
}

func TestDijkstra(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){
		"int64": dijkstra[int64], "float64": dijkstra[float64], "uint32": dijkstra[uint32],
		"int32": dijkstra[int32], "float32": dijkstra[float32],
	})
}

func dijkstra[W oracle.Weight](t *testing.T) {
	eachGraph(t, oracle.NonNegativeDomains[W](), 2, 48, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		c, compared := g.CSR(t), 0
		engine, err := search.NewSSSP(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, src := range sources(env.Rand(), g) {
			compared += checkSingle(t, env.Rand(), g, src, search.DijkstraInto[W],
				distances("Dijkstra", g.N, func(context.Context) (*search.Distances[W], error) { return search.Dijkstra(c, src) }),
				distances("DijkstraCtx", g.N, func(ctx context.Context) (*search.Distances[W], error) { return search.DijkstraCtx(ctx, c, src) }),
				distances("SSSP.From", g.N, func(context.Context) (*search.Distances[W], error) { return engine.From(src) }),
				distances("SSSP.FromCtx", g.N, func(ctx context.Context) (*search.Distances[W], error) { return engine.FromCtx(ctx, src) }))
		}
		return compared
	})
}

func TestBellmanFord(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){
		"int64": bellmanFord[int64], "float64": bellmanFord[float64], "uint32": bellmanFord[uint32],
		"int32": bellmanFord[int32], "float32": bellmanFord[float32],
	})
}

func bellmanFord[W oracle.Weight](t *testing.T) {
	eachGraph(t, oracle.Domains[W](oracle.DomainOvf, oracle.DomainNonFinite), 2, 48, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		compared := 0
		for _, src := range sources(env.Rand(), g) {
			compared += checkBellmanFord(t, env.Rand(), g, src)
		}
		return compared
	})
}

func checkBellmanFord[W oracle.Weight](t *testing.T, r *rand.Rand, g *oracle.Graph[W], src graph.NodeID) int {
	t.Helper()
	c := g.CSR(t)
	return checkSingle(t, r, g, src, search.BellmanFordInto[W],
		distances("BellmanFord", g.N, func(context.Context) (*search.Distances[W], error) { return search.BellmanFord(c, src) }),
		distances("BellmanFordCtx", g.N, func(ctx context.Context) (*search.Distances[W], error) { return search.BellmanFordCtx(ctx, c, src) }))
}

// arc is a shorthand for the fixed graphs.
type arc = oracle.Arc[int64]

// TestBellmanFordAdversarial runs graphs without a negative cycle on which the
// smallest-label-first order queues a node more than V times, the condition the
// queue count once mistook for a negative cycle (rmp #3634): the two
// counterexamples found there, and random complete DAGs of the same shape,
// whose node 1 improves along ever longer paths. A negative cycle appended to
// each must still be found.
func TestBellmanFordAdversarial(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	random := testfw.AtLeast(r, 150)
	inputs := make([]*oracle.Graph[int64], 0, 2+random)
	inputs = append(inputs,
		&oracle.Graph[int64]{N: 5, Arcs: []arc{
			{From: 0, To: 1}, {From: 0, To: 2}, {From: 0, To: 3}, {From: 0, To: 4},
			{From: 2, To: 1, W: -1}, {From: 3, To: 1, W: -2}, {From: 3, To: 2, W: -2}, {From: 4, To: 3, W: -2},
		}},
		&oracle.Graph[int64]{N: 5, Arcs: []arc{
			{From: 0, To: 1, W: 3}, {From: 0, To: 2, W: 3}, {From: 0, To: 3, W: 3}, {From: 0, To: 4, W: 3},
			{From: 2, To: 1, W: -1}, {From: 3, To: 1, W: -2}, {From: 3, To: 2, W: -2}, {From: 4, To: 3, W: -2},
		}},
	)
	for range random {
		n := testfw.IntBetween(r, 5, 14)
		g := &oracle.Graph[int64]{N: n}
		for v := 1; v < n; v++ {
			g.Arcs = append(g.Arcs, arc{From: 0, To: graph.NodeID(v)})
		}
		for u := 2; u < n; u++ {
			for v := 1; v < u; v++ {
				if r.IntN(5) > 0 {
					g.Arcs = append(g.Arcs, arc{From: graph.NodeID(u), To: graph.NodeID(v), W: -int64(r.IntN(4))})
				}
			}
		}
		inputs = append(inputs, g)
	}
	compared := 0
	for _, g := range inputs {
		if ref, ok := oracle.BellmanFord(g, 0); !ok || ref.Dist[1] >= 3 {
			t.Fatalf("not an adversarial input: %v", g)
		}
		cyclic := g.WithArcs(arc{From: 1, To: 2, W: -1}, arc{From: 2, To: 1, W: -1})
		for _, h := range []*oracle.Graph[int64]{g, cyclic} {
			compared += checkBellmanFord(t, r, h, 0)
			got, err := bellmanFordSource(t.Context(), search.NewCSRSource(h.CSR(t), nil), 0, h.N, oracle.NewAccount(t, 0))
			ref, ok := oracle.BellmanFord(h, 0)
			switch {
			case !ok:
				if !errors.Is(err, search.ErrNegativeCycle) {
					t.Errorf("BellmanFordSource: error %v, want ErrNegativeCycle", err)
				}
			case err != nil:
				t.Errorf("BellmanFordSource: %v", err)
			default:
				if err := judge(h, 0, ref, got); err != nil {
					t.Errorf("BellmanFordSource: %v", err)
				}
			}
			compared++
		}
		if t.Failed() {
			t.Fatalf("input: %v", g)
		}
	}
	t.Logf("%d answers compared", compared)
}

// TestMetamorphic compares Dijkstra and Bellman–Ford with themselves on
// transformed inputs whose effect on every distance is known.
func TestMetamorphic(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){
		"int64": metamorphic[int64], "float64": metamorphic[float64], "uint32": metamorphic[uint32],
	})
}

func metamorphic[W oracle.Weight](t *testing.T) {
	domains := oracle.NonNegativeDomains[W](oracle.DomainEmpty, oracle.DomainSingle)
	entries := map[string]func(c *csr.CSR[W], src graph.NodeID) (*search.Distances[W], error){
		"Dijkstra": search.Dijkstra[W], "BellmanFord": search.BellmanFord[W],
	}
	eachGraph(t, domains, 2, 32, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		r, compared := env.Rand(), 0
		for name, run := range entries {
			// same requires d(src, v) on h to be f(v, d(src, v) on g) for the ids
			// of g.
			same := func(law string, g, h *oracle.Graph[W], f func(v graph.NodeID, d W) W) {
				a, errA := run(g.CSR(t), g.Source)
				b, errB := run(h.CSR(t), g.Source)
				if err := errors.Join(errA, errB); err != nil {
					t.Errorf("%s, %s: %v", name, law, err)
					return
				}
				for v := range graph.NodeID(g.N) {
					da, okA := a.Distance(v)
					db, okB := b.Distance(v)
					if okA != okB || (okA && db != f(v, da)) {
						t.Errorf("%s, %s: id %d at %v (%t), before %v (%t)", name, law, v, db, okB, da, okA)
					}
				}
				compared++
			}
			keep := func(_ graph.NodeID, d W) W { return d }
			same("scaling by 2", g, g.MapWeights(func(a oracle.Arc[W]) W { return 2 * a.W }), func(_ graph.NodeID, d W) W { return 2 * d })

			// Potentials in [0, 100] keep every weight ≥ 100 non-negative.
			lifted := g.MapWeights(func(a oracle.Arc[W]) W { return a.W + 100 })
			p := make([]W, g.N)
			for v := range p {
				p[v] = W(r.IntN(101))
			}
			same("potentials", lifted, lifted.Reweight(p), func(v graph.NodeID, d W) W { return d + p[g.Source] - p[v] })

			i := r.IntN(len(g.Arcs))
			a := g.Arcs[i]
			same("subdivision", g, g.Subdivide(i, a.W/2), keep)
			a.W += W(1 + r.IntN(5))
			same("heavier parallel arc", g, g.WithArcs(a), keep)
			same("self-loop", g, g.WithArcs(oracle.Arc[W]{From: g.Source, To: g.Source, W: 1}), keep)
			compared += checkReversal(t, name, run, g)
		}
		return compared
	})
}

// checkReversal requires d(s, t) on g to equal d(t, s) on its reverse.
func checkReversal[W oracle.Weight](t *testing.T, name string, run func(*csr.CSR[W], graph.NodeID) (*search.Distances[W], error), g *oracle.Graph[W]) int {
	t.Helper()
	c := g.CSR(t)
	rev := c.BuildReverse()
	forward, err := run(c, g.Source)
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return 0
	}
	targets := []graph.NodeID{g.Source, g.Target, g.Arcs[0].From, g.Arcs[len(g.Arcs)-1].To}
	for _, dst := range targets {
		back, err := run(rev, dst)
		if err != nil {
			t.Errorf("%s on the reversed graph: %v", name, err)
			continue
		}
		a, okA := forward.Distance(dst)
		b, okB := back.Distance(g.Source)
		if a != b || okA != okB {
			t.Errorf("%s: d(%d, %d) = %v (%t), reversed %v (%t)", name, g.Source, dst, a, okA, b, okB)
		}
	}
	return len(targets)
}

// TestDetectors feeds the judges a Dijkstra that overlooks one relaxation: the
// production algorithm on a graph without one arc of a shortest path.
func TestDetectors(t *testing.T) {
	env := testfw.Begin(t)
	g := oracle.Generate[int64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 12})
	ref, _ := oracle.BellmanFord(g, g.Source)
	for i := range g.Arcs {
		h := g.WithoutArc(i)
		if other, _ := oracle.BellmanFord(h, g.Source); oracle.Identical(ref.Dist, other.Dist) == nil {
			continue
		}
		dist, parent, found := make([]int64, g.N), make([]graph.NodeID, g.N), make([]bool, g.N)
		got, err := into(search.DijkstraInto[int64], h.CSR(t), g.Source)(dist, parent, found)
		if err != nil {
			t.Fatal(err)
		}
		if oracle.CheckSSSP(g, g.Source, dist, parent, found) == nil {
			t.Error("the certificate accepts a search that overlooks an arc")
		}
		if judge(g, g.Source, ref, got) == nil {
			t.Error("the reference comparison accepts a search that overlooks an arc")
		}
		return
	}
	t.Fatal("no arc of the graph decides a distance")
}
