package oracle_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// TestDomainProperties draws every domain with every kind of weight type and
// checks the property that defines it, on the arc list and on the validated CSR.
func TestDomainProperties(t *testing.T) {
	env := testfw.Begin(t)
	t.Run("int64", func(t *testing.T) { domainProperties[int64](t, env.Fork()) })
	t.Run("float64", func(t *testing.T) { domainProperties[float64](t, env.Fork()) })
	t.Run("float32", func(t *testing.T) { domainProperties[float32](t, env.Fork()) })
	t.Run("int8", func(t *testing.T) { domainProperties[int8](t, env.Fork()) })
	t.Run("uint8", func(t *testing.T) { domainProperties[uint8](t, env.Fork()) })
}

func domainProperties[W oracle.Weight](t *testing.T, r *rand.Rand) {
	for _, d := range oracle.Domains[W]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 12) {
				spec := oracle.Spec{N: testfw.IntBetween(r, 1, 30), Weights: oracle.WeightKind(r.IntN(3))}
				g := oracle.Generate[W](r, d, spec)
				if err := checkDomain(g, d); err != nil {
					t.Fatalf("spec %+v: %v\n%s", spec, err, g)
				}
				c := g.CSR(t) // validates
				if got := int(c.MaxNodeID()); got != g.N {
					t.Fatalf("MaxNodeID %d, N %d", got, g.N)
				}
				if got := int(c.Order()); got != g.Order() {
					t.Fatalf("Order %d, want %d", got, g.Order())
				}
				if !slices.Equal(c.LiveMask(), g.Live()) {
					t.Fatalf("LiveMask %v, Live %v", c.LiveMask(), g.Live())
				}
			}
		})
	}
}

// checkDomain verifies the documented property of domain d.
func checkDomain[W oracle.Weight](g *oracle.Graph[W], d oracle.Domain) error {
	if g.N > 0 && (int(g.Source) >= g.N || int(g.Target) >= g.N) {
		return fmt.Errorf("endpoints %d and %d outside [0, %d)", g.Source, g.Target, g.N)
	}
	for v, live := range g.Live() {
		if live && len(g.Ghost) > 0 && g.Ghost[v] {
			return fmt.Errorf("ghost slot %d has an arc", v)
		}
	}
	ok, known := weightProperty(g, d)
	if !known {
		ok, known = shapeProperty(g, d)
	}
	if !known {
		return fmt.Errorf("domain %q has no property check", d)
	}
	if !ok {
		return fmt.Errorf("domain %s lacks its defining property", d)
	}
	return nil
}

func anyArc[W oracle.Weight](g *oracle.Graph[W], f func(a oracle.Arc[W]) bool) bool {
	return slices.ContainsFunc(g.Arcs, f)
}

// weightProperty reports whether g has the property of a domain defined by its
// weights, and whether d is one.
func weightProperty[W oracle.Weight](g *oracle.Graph[W], d oracle.Domain) (ok, known bool) {
	negativeArc := anyArc(g, func(a oracle.Arc[W]) bool { return a.W < 0 })
	fromSource := func() bool { _, fine := oracle.BellmanFord(g, g.Source); return !fine }
	switch d {
	case oracle.DomainNegW:
		return negativeArc && !oracle.HasNegativeCycle(g), true
	case oracle.DomainNegCycR:
		return oracle.HasNegativeCycle(g) && fromSource(), true
	case oracle.DomainNegCycU:
		return oracle.HasNegativeCycle(g) && !fromSource(), true
	case oracle.DomainZeroW:
		zero := g.Clone()
		zero.Arcs = slices.DeleteFunc(zero.Arcs, func(a oracle.Arc[W]) bool { return a.W != 0 })
		return !oracle.IsAcyclic(zero), true
	case oracle.DomainNegZero:
		return anyArc(g, func(a oracle.Arc[W]) bool { return a.W == 0 && (W(1)/2 == 0 || math.Signbit(float64(a.W))) }), true
	case oracle.DomainTies:
		_, weak := oracle.WCC(g)
		return !anyArc(g, func(a oracle.Arc[W]) bool { return a.W != g.Arcs[0].W || a.W == 0 }) && weak == 1, true
	case oracle.DomainOvf:
		return anyArc(g, func(a oracle.Arc[W]) bool { return a.W > 0 && a.W+a.W < a.W }), true
	case oracle.DomainNonFinite:
		return anyArc(g, func(a oracle.Arc[W]) bool { return math.IsNaN(float64(a.W)) || math.IsInf(float64(a.W), 0) }), true
	case oracle.DomainUnsigned:
		var zero W
		return zero-1 > 0, true
	}
	return false, false
}

// loopProperty reports whether some id has one loop, some id two, and some id
// with a loop no other arc.
func loopProperty(loops map[graph.NodeID]int, degree []int) bool {
	one, two, lone := false, false, false
	for v, n := range loops {
		one, two, lone = one || n == 1, two || n == 2, lone || degree[v] == 0
	}
	return one && two && lone
}

// shapeProperty is weightProperty for the domains defined by their shape.
func shapeProperty[W oracle.Weight](g *oracle.Graph[W], d oracle.Domain) (ok, known bool) {
	live := g.Live()
	labels, weak := oracle.WCC(g)
	pairs := map[[2]graph.NodeID][]W{}
	loops := map[graph.NodeID]int{}
	degree := make([]int, g.N) // without loops
	for _, a := range g.Arcs {
		pairs[[2]graph.NodeID{a.From, a.To}] = append(pairs[[2]graph.NodeID{a.From, a.To}], a.W)
		if a.From == a.To {
			loops[a.From]++
			continue
		}
		degree[a.From]++
		degree[a.To]++
	}
	joined := func(u, v graph.NodeID) bool { return len(pairs[[2]graph.NodeID{u, v}]) > 0 }
	switch d {
	case oracle.DomainEmpty:
		return g.N == 0 && len(g.Arcs) == 0, true
	case oracle.DomainSingle:
		return g.N == 1 && len(g.Arcs) == 0 && g.Order() == 1, true
	case oracle.DomainIso:
		return g.Order() == g.N && !live[0] && !live[g.N-1] && slices.Contains(live[1:g.N-1], false) && weak > 0, true
	case oracle.DomainGhost:
		return g.Ghost[0] && g.Ghost[g.N-1] && g.Order() < g.N && weak > 0, true
	case oracle.DomainLoop:
		return loopProperty(loops, degree), true
	case oracle.DomainPar:
		for _, w := range pairs {
			for i := range w {
				if slices.Contains(w[i+1:], w[i]) {
					return true, true
				}
			}
		}
		return false, true
	case oracle.DomainRecip:
		return anyArc(g, func(a oracle.Arc[W]) bool { return a.From != a.To && joined(a.To, a.From) }), true
	case oracle.DomainDisc:
		return weak >= 4 && len(loops) == 1 && labels[g.Source] != labels[g.Target], true
	case oracle.DomainDAG:
		return oracle.IsAcyclic(g) && len(g.Arcs) > 0, true
	case oracle.DomainCyc:
		return len(oracle.SCC(g)) == 1 && g.LiveCount() == g.N, true
	case oracle.DomainBip:
		return len(g.Arcs) > 0 && !anyArc(g, func(a oracle.Arc[W]) bool { return int(a.From) >= g.NLeft || int(a.To) < g.NLeft }), true
	case oracle.DomainDense:
		return len(g.Arcs) >= g.N*(g.N-1)/2, true
	case oracle.DomainSparse:
		return len(g.Arcs) == g.N-1 && weak == 1, true
	case oracle.DomainHub:
		return anyArc(g, func(a oracle.Arc[W]) bool {
			for u := range graph.NodeID(g.N) {
				if u != a.From && (!joined(a.From, u) || !joined(u, a.From)) {
					return false
				}
			}
			return true
		}), true
	case oracle.DomainClassic:
		return g.Facts != nil && g.Facts.Shape != "", true
	case oracle.DomainBigID:
		return g.N >= 8*g.LiveCount() && weak > 0, true
	}
	return false, false
}

// TestWeightKinds checks the documented range of each weight kind, and that
// sums of dyadic weights do not depend on the order of the additions.
func TestWeightKinds(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 20) {
		for kind, okay := range map[oracle.WeightKind]func(w float64) bool{
			oracle.WeightNonNeg:   func(w float64) bool { return w >= 0 && w <= 1<<20 && w*1024 == math.Trunc(w*1024) },
			oracle.WeightPositive: func(w float64) bool { return w > 0 && w*1024 == math.Trunc(w*1024) },
			oracle.WeightUnit:     func(w float64) bool { return w == 1 },
			oracle.WeightReal:     func(w float64) bool { return w >= 0 && w < 1000 },
		} {
			g := oracle.Generate[float64](r, oracle.DomainDense, oracle.Spec{N: 12, Weights: kind})
			var up, down float64
			for i, a := range g.Arcs {
				if !okay(a.W) {
					t.Fatalf("kind %d drew %v", kind, a.W)
				}
				up += a.W
				down += g.Arcs[len(g.Arcs)-1-i].W
			}
			if kind != oracle.WeightReal && up != down {
				t.Fatalf("kind %d: the sums %v and %v depend on the order", kind, up, down)
			}
		}
		g := oracle.Generate[int8](r, oracle.DomainNegW, oracle.Spec{N: 30})
		wide, _ := oracle.FloydWarshall(oracle.Convert[int64](g))
		narrow, ok := oracle.FloydWarshall(g)
		if !ok {
			t.Fatalf("int8 distances overflow: %s", g)
		}
		if err := oracle.SameMatrix(wide, func(i, j graph.NodeID) (int64, bool) {
			d, found := narrow.At(i, j)
			return int64(d), found
		}); err != nil {
			t.Fatalf("int8 distances overflow: %v\n%s", err, g)
		}
	}
}

// TestGenerateDeterministic checks that a graph depends on the seed only.
func TestGenerateDeterministic(t *testing.T) {
	env := testfw.Begin(t)
	seed := env.Rand().Uint64()
	for _, d := range oracle.Domains[int64]() {
		a := oracle.Generate[int64](oracle.SeedRand(seed), d, oracle.Spec{N: 20})
		b := oracle.Generate[int64](oracle.SeedRand(seed), d, oracle.Spec{N: 20})
		if err := oracle.Identical(a, b); err != nil {
			t.Errorf("domain %s, seed %x: %v", d, seed, err)
		}
	}
}

// TestProjections checks that Symmetric and Reverse are, array for array, the
// CSR projections they model: the convention ProjectUndirected and
// ProjectIncoming rest on.
func TestProjections(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	same := func(t *testing.T, what string, want *csr.CSR[int64], g *oracle.Graph[int64]) {
		t.Helper()
		got := g.CSR(t)
		if !slices.Equal(got.VerticesSlice(), want.VerticesSlice()) || !slices.Equal(got.EdgesSlice(), want.EdgesSlice()) ||
			!slices.Equal(got.WeightsSlice(), want.WeightsSlice()) || got.Order() != want.Order() {
			t.Fatalf("%s differs from the CSR's\n%s", what, g)
		}
	}
	for _, d := range oracle.Domains[int64]() {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 4) {
				g := oracle.Generate[int64](r, d, oracle.Spec{N: 16})
				if r.IntN(2) == 0 {
					g = g.ShuffleArcs(r)
				}
				c := g.CSR(t)
				same(t, "Symmetric", c.BuildSymmetric(), g.Symmetric())
				same(t, "Reverse", c.BuildReverse(), g.Reverse())
				acct := oracle.NewAccount(t, 0)
				b, err := c.BuildSymmetricBudget(acct)
				if err != nil {
					t.Fatal(err)
				}
				same(t, "Symmetric (budget)", b, g.Symmetric())
				b.Release()
				if err := oracle.SameArcs(g, oracle.FromCSR(c)); err != nil {
					t.Fatalf("FromCSR: %v", err)
				}
			}
		})
	}
}

// TestTransformations checks the metamorphic transformations against the
// references: each relation is proven by the source its godoc cites.
func TestTransformations(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, d := range oracle.NonNegativeDomains[int64](oracle.DomainEmpty) {
		t.Run(string(d), func(t *testing.T) {
			for range testfw.AtLeast(r, 4) {
				g := oracle.Generate[int64](r, d, oracle.Spec{N: 12})
				dist, _ := oracle.BellmanFord(g, g.Source)
				agree := func(what string, h *oracle.Graph[int64], src graph.NodeID, id func(graph.NodeID) graph.NodeID, want func(v graph.NodeID, w int64) int64) {
					t.Helper()
					got, ok := oracle.BellmanFord(h, src)
					if !ok {
						t.Fatalf("%s: negative cycle", what)
					}
					for v := range graph.NodeID(g.N) {
						w, reached := dist.At(v)
						x, found := got.At(id(v))
						if found != reached || (found && x != want(v, w)) {
							t.Fatalf("%s: id %d: %v, %t; want %v, %t\n%s", what, v, x, found, want(v, w), reached, g)
						}
					}
				}
				same := func(v graph.NodeID) graph.NodeID { return v }
				keep := func(_ graph.NodeID, w int64) int64 { return w }

				perm := oracle.RandomPerm(r, g.N)
				agree("Relabel", g.Relabel(perm), perm[g.Source], func(v graph.NodeID) graph.NodeID { return perm[v] }, keep)
				agree("ShuffleArcs", g.ShuffleArcs(r), g.Source, same, keep)
				agree("Append", g.Append(2, 3), g.Source, same, keep)
				spread, at := g.Interleave(r, 2, 3)
				if spread.Order() != g.Order()+2 || spread.N != g.N+5 {
					t.Fatalf("Interleave: order %d of %d ids from %d of %d", spread.Order(), spread.N, g.Order(), g.N)
				}
				agree("Interleave", spread, spread.Source, func(v graph.NodeID) graph.NodeID { return at[v] }, keep)
				agree("Duplicate", g.Duplicate(3), g.Source, same, keep)
				agree("MinCollapse", g.MinCollapse(), g.Source, same, keep)
				agree("Union", g.Union(g), g.Source, same, keep)
				agree("MapWeights", g.MapWeights(func(a oracle.Arc[int64]) int64 { return 4 * a.W }), g.Source, same,
					func(_ graph.NodeID, w int64) int64 { return 4 * w })
				p := make([]int64, g.N)
				for i := range p {
					p[i] = r.Int64N(100)
				}
				agree("Reweight", g.Reweight(p), g.Source, same,
					func(v graph.NodeID, w int64) int64 { return w + p[g.Source] - p[v] })
				if len(g.Arcs) > 0 {
					i := r.IntN(len(g.Arcs))
					agree("Subdivide", g.Subdivide(i, r.Int64N(g.Arcs[i].W+1)), g.Source, same, keep)
					a := g.Arcs[i]
					a.W++
					agree("WithArcs", g.WithArcs(a), g.Source, same, keep)
				}
				back, _ := oracle.BellmanFord(g.Reverse(), g.Target)
				w, reached := dist.At(g.Target)
				if x, found := back.At(g.Source); found != reached || x != w {
					t.Fatalf("Reverse: %v, %t; want %v, %t", x, found, w, reached)
				}
			}
		})
	}
}
