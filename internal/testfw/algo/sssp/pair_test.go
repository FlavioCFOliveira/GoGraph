package sssp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// route is a point-to-point result.
type route[W oracle.Weight] struct {
	Nodes []graph.NodeID
	Cost  W
}

func wrap[W oracle.Weight](nodes []graph.NodeID, cost W, err error) (route[W], error) {
	return route[W]{nodes, cost}, err
}

var errNone = errors.New("none")

// orNone names a nil error in a message that wraps one.
func orNone(err error) error {
	if err == nil {
		return errNone
	}
	return err
}

// judgeRoute requires a valid path of the reported cost, which is the distance
// want unless detour allows more, or ErrNoPath when dst is unreachable.
func judgeRoute[W oracle.Weight](g *oracle.Graph[W], src, dst graph.NodeID, want W, reached, detour bool, got route[W], err error) error {
	if !reached {
		if !errors.Is(err, search.ErrNoPath) || got.Nodes != nil {
			return fmt.Errorf("%d→%d is unreachable: path %v, error %w, want ErrNoPath", src, dst, got.Nodes, orNone(err))
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("%d→%d: %w", src, dst, err)
	}
	if got.Cost != want && (!detour || got.Cost < want) {
		return fmt.Errorf("%d→%d costs %v, the distance is %v", src, dst, got.Cost, want)
	}
	return oracle.CheckPath(g, src, dst, got.Nodes, got.Cost)
}

// pairs returns endpoints to query: the suggested ones, equal ones, random
// ones, and each side outside the id space.
func pairs[W oracle.Weight](r *rand.Rand, g *oracle.Graph[W]) [][2]graph.NodeID {
	n := graph.NodeID(g.N)
	out := [][2]graph.NodeID{{n, n}}
	if g.N == 0 {
		return out
	}
	any := func() graph.NodeID { return graph.NodeID(r.IntN(g.N)) }
	out = append(out, [2]graph.NodeID{g.Source, g.Target}, [2]graph.NodeID{g.Source, g.Source}, [2]graph.NodeID{n, any()}, [2]graph.NodeID{any(), n + 3})
	for range 6 {
		out = append(out, [2]graph.NodeID{any(), any()})
	}
	return out
}

func TestAStar(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){
		"int64": aStar[int64], "float64": aStar[float64], "uint32": aStar[uint32], "float32": aStar[float32],
	})
}

// heuristic is a heuristic with whether it is admissible.
type heuristic[W oracle.Weight] struct {
	name       string
	h          func(graph.NodeID) W
	admissible bool
}

// heuristics returns heuristics towards dst built from the true distances: the
// zero one, fractions of the distance (consistent for floats, only admissible
// for integers, whose quarters are rounded down), a random fraction per id
// (admissible, not consistent), and twice the distance (not admissible).
// Quarters of dyadic weights are exact.
func heuristics[W oracle.Weight](r *rand.Rand, g *oracle.Graph[W], dst graph.NodeID) []heuristic[W] {
	to := make([]W, g.N)
	if dst < graph.NodeID(g.N) {
		d, _ := oracle.BellmanFord(g.Reverse(), dst)
		for v := range to {
			to[v], _ = d.At(graph.NodeID(v)) // 0, a lower bound, where dst is out of reach
		}
	}
	quarters := make([]W, g.N)
	for v := range quarters {
		quarters[v] = W(r.IntN(5))
	}
	return []heuristic[W]{
		{"zero", func(graph.NodeID) W { return 0 }, true},
		{"quarter", func(v graph.NodeID) W { return to[v] / 4 }, true},
		{"exact", func(v graph.NodeID) W { return to[v] }, true},
		{"random fraction", func(v graph.NodeID) W { return to[v] / 4 * quarters[v] }, true},
		{"double", func(v graph.NodeID) W { return 2 * to[v] }, false},
	}
}

func aStar[W oracle.Weight](t *testing.T) {
	eachGraph(t, oracle.NonNegativeDomains[W](), 2, 48, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		r, c, compared := env.Rand(), g.CSR(t), 0
		for _, p := range pairs(r, g) {
			src, dst := p[0], p[1]
			ref, _ := refer(g, src)
			want, reached := ref.At(dst)
			for _, h := range heuristics(r, g, dst) {
				got, err := wrap(search.AStar(c, src, dst, h.h))
				if err := judgeRoute(g, src, dst, want, reached, !h.admissible, got, err); err != nil {
					t.Errorf("heuristic %s: %v", h.name, err)
				}
				again, ctxErr := wrap(search.AStarCtx(t.Context(), c, src, dst, h.h))
				if (err == nil) != (ctxErr == nil) || oracle.Identical(got, again) != nil {
					t.Errorf("AStarCtx, %d→%d, heuristic %s: %v (%v), AStar gives %v (%v)", src, dst, h.name, again, ctxErr, got, err)
				}
				reused := make([]graph.NodeID, r.IntN(4), 64)
				base := oracle.Variant[route[W]]{Name: "AStar", Run: func(context.Context) (route[W], error) { return got, err }}
				oracle.DuelBuffers(t, r, g.N, base, func(dist []W, parent []graph.NodeID, found []bool) (route[W], error) {
					cost, err := search.AStarInto(t.Context(), c, src, dst, h.h, dist, parent, found, &reused)
					return route[W]{reused, cost}, err
				}, nil)
				compared += 4
			}
		}
		return compared
	})
}

func TestBidirectionalDijkstra(t *testing.T) {
	testfw.Begin(t)
	forWeights(t, map[string]func(t *testing.T){
		"int64": biDijkstra[int64], "float64": biDijkstra[float64], "uint32": biDijkstra[uint32], "float32": biDijkstra[float32],
	})
}

func biDijkstra[W oracle.Weight](t *testing.T) {
	eachGraph(t, oracle.NonNegativeDomains[W](), 4, 48, func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int {
		c, compared := g.CSR(t), 0
		rev := c.BuildReverse()
		for _, p := range pairs(env.Rand(), g) {
			src, dst := p[0], p[1]
			ref, _ := refer(g, src)
			want, reached := ref.At(dst)
			got, err := wrap(search.BidirectionalDijkstra(c, src, dst))
			if err := judgeRoute(g, src, dst, want, reached, false, got, err); err != nil {
				t.Error(err)
			}
			on, onErr := wrap(search.BidirectionalDijkstraOn(c, rev, src, dst))
			onCtx, onCtxErr := wrap(search.BidirectionalDijkstraOnCtx(t.Context(), c, rev, src, dst))
			for name, other := range map[string]error{
				"On":    errors.Join(sameOutcome(err, onErr), oracle.Identical(got, on)),
				"OnCtx": errors.Join(sameOutcome(err, onCtxErr), oracle.Identical(got, onCtx)),
			} {
				if other != nil {
					t.Errorf("BidirectionalDijkstra%s, %d→%d: %v", name, src, dst, other)
				}
			}
			compared += 3
		}
		return compared
	})
}

// sameOutcome requires both runs to succeed or both to report ErrNoPath.
func sameOutcome(a, b error) error {
	if (a == nil) != (b == nil) || errors.Is(a, search.ErrNoPath) != errors.Is(b, search.ErrNoPath) {
		return fmt.Errorf("errors %w and %w", orNone(a), orNone(b))
	}
	return nil
}

// TestPoisonedHeuristic requires ErrInvalidInput from every A* entry point as
// soon as a heuristic returns a non-finite value, at the source or later.
func TestPoisonedHeuristic(t *testing.T) {
	env := testfw.Begin(t)
	g := oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 16})
	c := g.CSR(t)
	compared := 0
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		for name, at := range map[string]func(graph.NodeID) bool{
			"source":     func(v graph.NodeID) bool { return v == g.Source },
			"successors": func(v graph.NodeID) bool { return v != g.Source },
		} {
			h := func(v graph.NodeID) float64 {
				if at(v) {
					return bad
				}
				return 0
			}
			_, _, err := search.AStar(c, g.Source, g.Target, h)
			_, _, ctxErr := search.AStarCtx(t.Context(), c, g.Source, g.Target, h)
			var nodes []graph.NodeID
			_, intoErr := search.AStarInto(t.Context(), c, g.Source, g.Target, h, make([]float64, g.N), make([]graph.NodeID, g.N), make([]bool, g.N), &nodes)
			_, _, srcErr := search.AStarSource(t.Context(), search.NewCSRSource(c, nil), g.Source, g.Target, h, oracle.NewAccount(t, 0))
			for i, err := range []error{err, ctxErr, intoErr, srcErr} {
				if !errors.Is(err, search.ErrInvalidInput) {
					t.Errorf("entry point %d, %v at the %s: error %v, want ErrInvalidInput", i, bad, name, err)
				}
				compared++
			}
		}
	}
	if compared != 24 {
		t.Errorf("%d answers compared, want 24", compared)
	}
}
