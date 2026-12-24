package structure_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// moved returns values at the ids place maps the old ones to, and 0 at the other
// ids of [0, n).
func moved[V int | int64](values []V, n int, place []graph.NodeID) []V {
	out := make([]V, n)
	for v, x := range values {
		out[place[v]] = x
	}
	return out
}

// rounds returns the number of graphs drawn from domain d: more from the classic
// shapes, of which only some have a closed-form answer.
func rounds(env *testfw.Env, d oracle.Domain) int {
	n := testfw.AtLeast(env.Rand(), 8)
	if d == oracle.DomainClassic {
		n *= 4
	}
	return n
}

// ---------------------------------------------------------------------------
// k-core

// TestKCore compares the coreness of every id with the definition on every
// domain, and checks the certificate and the relations of the definition.
func TestKCore(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, facts, deepest, raised := 0, 0, 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range rounds(env, d) {
				g := draw(env, d, 4, 32, 16)
				want := oracle.Coreness(g)
				check := func(what string, h *oracle.Graph[float64], want []int) []int {
					t.Helper()
					got := search.KCore(symmetric(t, h))
					must(t, what, h, oracle.Identical(want, got))
					must(t, what, h, oracle.CheckCoreness(h, got))
					compared++
					return got
				}
				base := check(string(d), g, want)
				if g.N > 0 {
					deepest = max(deepest, slices.Max(base))
				}
				if g.Facts != nil && g.Facts.Degeneracy >= 0 {
					if got := slices.Max(base); got != g.Facts.Degeneracy {
						t.Errorf("%s: degeneracy %d, want %d", g.Facts.Shape, got, g.Facts.Degeneracy)
					}
					facts++
				}
				perm := oracle.RandomPerm(r, g.N)
				check("relabelled", g.Relabel(perm), moved(want, g.N, perm))
				padded, place := g.Interleave(r, 2, 2)
				check("padded", padded, moved(want, padded.N, place))
				h := draw(env, oracle.DomainPar, 4, 12, 0)
				check("disjoint union", g.Union(h), slices.Concat(want, oracle.Coreness(h)))
				check("shuffled runs", g.ShuffleArcs(r), want)

				// One more edge raises each coreness by at most one
				// (Sariyüce et al., PVLDB 6(6), 2013): without it, the
				// (k+1)-core of the larger graph has minimum degree k.
				if g.N < 2 {
					continue
				}
				u := r.IntN(g.N)
				v := (u + 1 + r.IntN(g.N-1)) % g.N
				after := search.KCore(symmetric(t, g.WithArcs(oracle.Arc[float64]{From: graph.NodeID(u), To: graph.NodeID(v), W: 1})))
				for x := range after {
					if diff := after[x] - base[x]; diff < 0 || diff > 1 {
						t.Fatalf("edge %d–%d changes the coreness of %d from %d to %d\n%s", u, v, x, base[x], after[x], g)
					}
				}
				raised++
			}
		})
	}
	t.Logf("%d comparisons, %d closed-form answers, largest coreness %d", compared, facts, deepest)
	if compared < 500 || facts < 3 || deepest < 5 || raised < 80 {
		t.Errorf("%d comparisons, %d closed-form answers, largest coreness %d, %d added edges: too few", compared, facts, deepest, raised)
	}
}

// ---------------------------------------------------------------------------
// Triangles

type triangles struct {
	Total   int64
	PerNode []int64
}

func packed(total int64, perNode []int64, err error) (triangles, error) {
	return triangles{total, perNode}, err
}

func count(c *csr.CSR[float64]) triangles {
	total, perNode := search.CountTriangles(c)
	return triangles{total, perNode}
}

// TestTriangles compares the triangle counts with an enumeration of the
// adjacency matrix on simple graphs drawn from every domain.
func TestTriangles(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, facts, common := 0, 0, 0
	var most int64
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range rounds(env, d) {
				full := draw(env, d, 4, 32, 10)
				g := full.Simple(true)
				var want triangles
				want.Total, want.PerNode = oracle.Triangles(g)
				check := func(what string, h *oracle.Graph[float64], want triangles) {
					t.Helper()
					got := count(symmetric(t, h))
					must(t, what, h, oracle.Identical(want, got))
					must(t, what, h, oracle.CheckTriangles(h, got.Total, got.PerNode))
					compared++
				}
				check(string(d), g, want)
				most = max(most, want.Total)
				if full.Facts != nil && full.Facts.Triangles >= 0 {
					if want.Total != int64(full.Facts.Triangles) {
						t.Errorf("%s: %d triangles, want %d", full.Facts.Shape, want.Total, full.Facts.Triangles)
					}
					facts++
				}
				perm := oracle.RandomPerm(r, g.N)
				check("relabelled", g.Relabel(perm), triangles{want.Total, moved(want.PerNode, g.N, perm)})
				padded, place := g.Interleave(r, 2, 2)
				check("padded", padded, triangles{want.Total, moved(want.PerNode, padded.N, place)})
				h := draw(env, oracle.DomainDense, 4, 9, 0).Simple(true)
				total, perNode := oracle.Triangles(h)
				check("disjoint union", g.Union(h), triangles{want.Total + total, slices.Concat(want.PerNode, perNode)})
				if g.N < 2 {
					continue
				}
				// The documentation excludes a self-loop from every triangle.
				loops := g.Clone()
				for range 3 {
					v := graph.NodeID(r.IntN(g.N))
					loops.Arcs = append(loops.Arcs, oracle.Arc[float64]{From: v, To: v})
				}
				check("self-loops", loops, want)

				// A new edge u–v closes one triangle per common neighbour.
				near := make([]map[graph.NodeID]bool, g.N)
				for i := range near {
					near[i] = map[graph.NodeID]bool{}
				}
				for _, a := range g.Arcs {
					near[a.From][a.To], near[a.To][a.From] = true, true
				}
				u := graph.NodeID(r.IntN(g.N))
				v := graph.NodeID((int(u) + 1 + r.IntN(g.N-1)) % g.N)
				if near[u][v] {
					continue
				}
				shared := int64(0)
				for x := range near[u] {
					if near[v][x] {
						shared++
					}
				}
				if got := count(symmetric(t, g.WithArcs(oracle.Arc[float64]{From: u, To: v}))).Total; got != want.Total+shared {
					t.Fatalf("edge %d–%d with %d common neighbours: %d triangles, %d before\n%s", u, v, shared, got, want.Total, g)
				}
				common += int(min(shared, 1))
			}
		})
	}
	t.Logf("%d comparisons, %d closed-form answers, at most %d triangles, %d new edges closed one", compared, facts, most, common)
	if compared < 500 || facts < 3 || most < 50 || common < 10 {
		t.Errorf("%d comparisons, %d closed-form answers, at most %d triangles, %d new edges closed one: too few", compared, facts, most, common)
	}
}

// TestTriangleVariants requires every form of triangle counting to be
// bit-identical to the serial one, on multigraphs too, where the count itself is
// not defined.
func TestTriangleVariants(t *testing.T) {
	env := testfw.Begin(t)
	counted := 0
	for _, d := range []oracle.Domain{
		oracle.DomainEmpty, oracle.DomainGhost, oracle.DomainDense, oracle.DomainHub, oracle.DomainPar, oracle.DomainRecip, oracle.DomainBigID,
	} {
		t.Run(string(d), func(t *testing.T) {
			g := draw(env, d, 20, 40, 10)
			c := symmetric(t, g)
			base := oracle.Variant[triangles]{Name: "CountTriangles", Run: func(context.Context) (triangles, error) { return count(c), nil }}
			if count(c).Total > 0 {
				counted++
			}
			oracle.Duel(t, base, oracle.Variant[triangles]{Name: "ctx", Run: func(ctx context.Context) (triangles, error) {
				return packed(search.CountTrianglesCtx(ctx, c))
			}})
			oracle.DuelParallel(t, base, g.LiveCount(), func(workers int) (triangles, error) {
				total, perNode := search.CountTrianglesParallel(c, workers)
				return triangles{total, perNode}, nil
			}, nil)
			oracle.DuelParallel(t, base, g.LiveCount(), func(workers int) (triangles, error) {
				return packed(search.CountTrianglesParallelCtx(context.Background(), c, workers))
			}, nil)
		})
	}
	if counted < 3 {
		t.Errorf("only %d graphs had a triangle", counted)
	}
}

// ---------------------------------------------------------------------------
// Biconnected components

// checkBCC requires res to be exactly the blocks, bridges and articulation
// points given, whose order the documentation leaves open except that the
// articulation points are ascending.
func checkBCC(g *oracle.Graph[float64], res search.BCCResult, blocks [][]graph.NodeID, bridges [][2]graph.NodeID, cuts []graph.NodeID) error {
	if err := oracle.CheckBlocks(g, res.Components, res.Bridges, res.Articulation); err != nil {
		return fmt.Errorf("certificate: %w", err)
	}
	if err := oracle.SameClasses(blocks, res.Components); err != nil {
		return fmt.Errorf("blocks: %w", err)
	}
	if err := oracle.SameBridges(bridges, res.Bridges); err != nil {
		return fmt.Errorf("bridges: %w", err)
	}
	got := slices.Clone(res.Articulation)
	slices.Sort(got)
	if err := oracle.Identical(cuts, got); err != nil {
		return fmt.Errorf("articulation points: %w", err)
	}
	return nil
}

// TestBCC compares the blocks with those of Menger's theorem, and the bridges
// and articulation points with those found by removal, on every domain.
func TestBCC(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared, cut, bridged, copied, inside := 0, 0, 0, 0, 0
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 6) {
				g := draw(env, d, 4, 12, 4)
				blocks, bridges, cuts := oracle.Blocks(g), oracle.Bridges(g), oracle.ArticulationPoints(g)
				res := search.HopcroftTarjanBCC(symmetric(t, g))
				must(t, string(d), g, checkBCC(g, res, blocks, bridges, cuts))
				must(t, "shuffled runs", g, checkBCC(g, search.HopcroftTarjanBCC(symmetric(t, g.ShuffleArcs(r))), blocks, bridges, cuts))
				compared += 2
				cut += min(1, len(cuts))

				perm := oracle.RandomPerm(r, g.N)
				to := func(ids []graph.NodeID) []graph.NodeID {
					out := make([]graph.NodeID, len(ids))
					for i, v := range ids {
						out[i] = perm[v]
					}
					slices.Sort(out)
					return out
				}
				pb, pr := make([][]graph.NodeID, len(blocks)), make([][2]graph.NodeID, len(bridges))
				for i, b := range blocks {
					pb[i] = to(b)
				}
				for i, b := range bridges {
					pr[i] = [2]graph.NodeID{perm[b[0]], perm[b[1]]}
				}
				h := g.Relabel(perm)
				must(t, "relabelled", h, checkBCC(h, search.HopcroftTarjanBCC(symmetric(t, h)), pb, pr, to(cuts)))
				compared++

				// A parallel copy of a bridge removes exactly that bridge.
				if len(bridges) > 0 {
					bridged++
					i := r.IntN(len(bridges))
					h := g.WithArcs(oracle.Arc[float64]{From: bridges[i][1], To: bridges[i][0]})
					must(t, "doubled bridge", h, checkBCC(h, search.HopcroftTarjanBCC(symmetric(t, h)), blocks, slices.Delete(slices.Clone(bridges), i, i+1), cuts))
					copied++
				}
				// A new edge inside a block of three or more ids changes nothing.
				for _, b := range blocks {
					if len(b) < 3 {
						continue
					}
					i := r.IntN(len(b))
					h := g.WithArcs(oracle.Arc[float64]{From: b[i], To: b[(i+1+r.IntN(len(b)-1))%len(b)]})
					must(t, "edge inside a block", h, checkBCC(h, search.HopcroftTarjanBCC(symmetric(t, h)), blocks, bridges, cuts))
					inside++
					break
				}

				// Beyond the reach of the block reference: the certificate, and
				// the references by removal.
				large := draw(env, d, 13, 32, 10)
				res = search.HopcroftTarjanBCC(symmetric(t, large))
				must(t, "larger graph", large, oracle.CheckBlocks(large, res.Components, res.Bridges, res.Articulation))
				must(t, "larger graph", large, checkBCC(large, res, res.Components, oracle.Bridges(large), oracle.ArticulationPoints(large)))
				compared++
			}
		})
	}
	t.Logf("%d comparisons, %d graphs with an articulation point, %d with a bridge, %d edges added inside a block", compared, cut, bridged, inside)
	if compared < 300 || cut < 20 || bridged < 20 || copied < 20 || inside < 40 {
		t.Errorf("%d comparisons, %d graphs with an articulation point, %d with a bridge, %d edges added inside a block: too few", compared, cut, bridged, inside)
	}
}

// TestDetectsParallelBridge proves the certificate rejects an answer that calls
// a doubled edge a bridge.
func TestDetectsParallelBridge(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 10) {
		g := draw(env, oracle.DomainSparse, 4, 12, 0) // a tree: every edge is a bridge
		a := testfw.Pick(r, g.Arcs)
		h := g.WithArcs(a)
		res := search.HopcroftTarjanBCC(symmetric(t, h))
		must(t, "HopcroftTarjanBCC", h, oracle.CheckBlocks(h, res.Components, res.Bridges, res.Articulation))
		wrong := append(slices.Clone(res.Bridges), [2]graph.NodeID{a.From, a.To})
		if oracle.CheckBlocks(h, res.Components, wrong, res.Articulation) == nil {
			t.Errorf("the doubled edge %d–%d is accepted as a bridge\n%s", a.From, a.To, h)
		}
	}
}

// ---------------------------------------------------------------------------
// Variants, goldens, errors

// TestVariants duels the context forms with the plain ones and runs every
// algorithm from several goroutines on a shared CSR.
func TestVariants(t *testing.T) {
	env := testfw.Begin(t)
	for _, d := range []oracle.Domain{oracle.DomainEmpty, oracle.DomainGhost, oracle.DomainPar, oracle.DomainDisc, oracle.DomainDense} {
		c := symmetric(t, draw(env, d, 10, 30, 0))
		core, err := search.KCoreCtx(t.Context(), c)
		must(t, "KCoreCtx", d, err)
		must(t, "KCoreCtx", d, oracle.Identical(search.KCore(c), core))
		bcc, err := search.HopcroftTarjanBCCCtx(t.Context(), c)
		must(t, "HopcroftTarjanBCCCtx", d, err)
		must(t, "HopcroftTarjanBCCCtx", d, oracle.Identical(search.HopcroftTarjanBCC(c), bcc))
		concurrently(t, "KCore", core, func() []int { return search.KCore(c) })
		concurrently(t, "HopcroftTarjanBCC", bcc, func() search.BCCResult { return search.HopcroftTarjanBCC(c) })
		concurrently(t, "CountTriangles", count(c), func() triangles { return count(c) })
	}
}

// TestStore duels the store entry points with the CSR ones and checks their
// error contract.
func TestStore(t *testing.T) {
	env := testfw.Begin(t)
	const workers = 3
	for _, d := range []oracle.Domain{oracle.DomainGhost, oracle.DomainPar, oracle.DomainRecip} {
		t.Run(string(d), func(t *testing.T) {
			ls := oracle.LoadStore(t, env, draw(env, d, 10, 16, 0))
			checkStore(t, ls, "KCoreStore", search.KCoreCtx[float64], search.KCoreStore[float64])
			checkStore(t, ls, "HopcroftTarjanBCCStore", search.HopcroftTarjanBCCCtx[float64], search.HopcroftTarjanBCCStore[float64])
			checkStore(t, ls, "CountTrianglesStore",
				func(ctx context.Context, c *csr.CSR[float64]) (triangles, error) {
					return packed(search.CountTrianglesCtx(ctx, c))
				},
				func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (triangles, error) {
					return packed(search.CountTrianglesStore(ctx, src, f, b))
				})
			checkStore(t, ls, "CountTrianglesParallelStore",
				func(ctx context.Context, c *csr.CSR[float64]) (triangles, error) {
					return packed(search.CountTrianglesCtx(ctx, c))
				},
				func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (triangles, error) {
					return packed(search.CountTrianglesParallelStore(ctx, src, f, b, workers))
				})
		})
	}
}

// TestGoldens compares the three algorithms with networkx.
func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	compared := 0
	for _, f := range golden.LoadFamily(t, "kcore") {
		g := f.Graph(t)
		must(t, f.ID(), g, oracle.Identical(f.Values.Ints(t, "coreness"), search.KCore(symmetric(t, g))))
		compared++
	}
	for _, f := range golden.LoadFamily(t, "triangles") {
		g := f.Graph(t)
		want := triangles{Total: int64(f.Values.Int(t, "total"))}
		for _, n := range f.Values.Ints(t, "per_node") {
			want.PerNode = append(want.PerNode, int64(n))
		}
		must(t, f.ID(), g, oracle.Identical(want, count(symmetric(t, g))))
		compared++
	}
	for _, f := range golden.LoadFamily(t, "bcc") {
		g := f.Graph(t)
		cuts := f.Values.Nodes(t, "articulation")
		slices.Sort(cuts)
		must(t, f.ID(), g, checkBCC(g, search.HopcroftTarjanBCC(symmetric(t, g)), f.Values.Classes(t, "blocks"), f.Values.Pairs(t, "bridges"), cuts))
		compared++
	}
	t.Logf("%d comparisons", compared)
}

// TestGraphalyticsLCC compares the local clustering coefficients derived from
// the triangle counts with the Graphalytics reference output. The directed
// example is outside the undirected definition and is refused.
func TestGraphalyticsLCC(t *testing.T) {
	env := testfw.Begin(t)
	const name = "example-undirected"
	datasets.Require(t, env, name)
	a, err := datasets.Arcs(t.Context(), env, name)
	must(t, "arcs", name, err)
	c, err := a.CSR()
	must(t, "CSR", name, err)
	sym := c.BuildSymmetric()
	ref, err := datasets.Reference(name, datasets.AlgoLCC)
	must(t, "reference", name, err)
	_, parallel := search.CountTrianglesParallel(sym, 2)
	for what, perNode := range map[string][]int64{"CountTriangles": count(sym).PerNode, "CountTrianglesParallel": parallel} {
		lcc, err := datasets.LCCValues(a, sym, perNode)
		must(t, what, name, err)
		_, err = datasets.EpsilonMatch(lcc, ref.Floats)
		must(t, what, name, err)
	}
}

// TestErrors checks the cancellation contract: that every context form refuses a
// cancelled context, and how often the serial ones poll.
func TestErrors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	path := &oracle.Graph[float64]{N: 9000}
	for i := range path.N - 1 {
		path.Arcs = append(path.Arcs, oracle.Arc[float64]{From: graph.NodeID(i), To: graph.NodeID(i + 1)})
	}
	long := symmetric(t, path)
	complete := &oracle.Graph[float64]{N: 45}
	for u := range complete.N {
		for v := range u {
			complete.Arcs = append(complete.Arcs, oracle.Arc[float64]{From: graph.NodeID(u), To: graph.NodeID(v)})
		}
	}
	clique := symmetric(t, complete)
	parts := testfw.IntBetween(r, 5, 9)
	islands := draw(env, oracle.DomainCyc, 4, 8, 0)
	for range parts - 1 {
		islands = islands.Union(draw(env, oracle.DomainCyc, 4, 8, 0))
	}
	many := symmetric(t, islands)

	for _, a := range []struct {
		name  string
		polls int // the least number of polls the documented granularity implies
		run   func(ctx context.Context) error
	}{
		// On entry and every 4096 of the 9000 peeled ids.
		{"KCoreCtx", 1 + path.N/oracle.GranularityOf("kcore").Steps, func(ctx context.Context) error {
			out, err := search.KCoreCtx(ctx, long)
			if err != nil && out != nil {
				t.Errorf("KCoreCtx returns %d values with the error %v", len(out), err)
			}
			return err
		}},
		// Every 4096 candidate pairs; each of the C(45,3) = 14190 triangles is one.
		{"CountTrianglesCtx", 14190 / oracle.GranularityOf("triangles").Steps, func(ctx context.Context) error {
			total, out, err := search.CountTrianglesCtx(ctx, clique)
			if err != nil && (out != nil || total != 0) {
				t.Errorf("CountTrianglesCtx returns %d and %d values with the error %v", total, len(out), err)
			}
			return err
		}},
		// The godoc of HopcroftTarjanBCCCtx: once per outer DFS root, that is
		// per connected component with an arc.
		{"HopcroftTarjanBCCCtx", parts, func(ctx context.Context) error {
			out, err := search.HopcroftTarjanBCCCtx(ctx, many)
			if err != nil && (out.Components != nil || out.Bridges != nil || out.Articulation != nil) {
				t.Errorf("HopcroftTarjanBCCCtx returns a result with the error %v", err)
			}
			return err
		}},
	} {
		t.Run(a.name, func(t *testing.T) {
			(&oracle.Errors{Name: a.name, Ctx: a.run}).Check(t)
			oracle.CheckPolls(t, a.polls, a.run)
		})
	}
	(&oracle.Errors{Name: "CountTrianglesParallelCtx", Ctx: func(ctx context.Context) error {
		_, _, err := search.CountTrianglesParallelCtx(ctx, clique, 4)
		return err
	}}).Check(t)
}
