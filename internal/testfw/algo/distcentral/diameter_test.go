package distcentral

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// outcome is the result of the diameter entry points.
type outcome struct {
	Lo, Hi int
	Exact  bool
}

func wrap(lo, hi int, exact bool, err error) (outcome, error) { return outcome{lo, hi, exact}, err }

func diameter[W any](sym *csr.CSR[W]) outcome {
	lo, hi, exact := search.Diameter(sym)
	return outcome{lo, hi, exact}
}

// judgeDiameter requires a run that was not cancelled to be exact and equal to
// d.
func judgeDiameter(d int, got outcome) error {
	if !got.Exact {
		return fmt.Errorf("%+v is not exact", got)
	}
	return oracle.CheckDiameterBounds(got.Lo, got.Hi, got.Exact, d)
}

func TestDiameter(t *testing.T) {
	testfw.Begin(t)
	eachGraph(t, oracle.Domains[int64](), 6, 64, func(t *testing.T, env *testfw.Env, g *oracle.Graph[int64]) int {
		sym := g.CSR(t).BuildSymmetric()
		d := oracle.Diameter(g)
		got := diameter(sym)
		if err := judgeDiameter(d, got); err != nil {
			t.Error(err)
		}
		again, err := wrap(search.DiameterCtx(t.Context(), sym))
		if err := errors.Join(err, oracle.Identical(got, again)); err != nil {
			t.Errorf("DiameterCtx: %v", err)
		}
		if g.Facts != nil && g.Facts.Diameter >= 0 && g.Facts.Diameter != got.Lo {
			t.Errorf("diameter %d of %s, the closed form gives %d", got.Lo, g.Facts.Shape, g.Facts.Diameter)
		}
		return 2 + checkGrowth(t, env, g, d) + checkCancelled(t, sym, d, 1)
	})
}

// checkGrowth changes the graph in ways whose effect on the diameter is known.
func checkGrowth(t *testing.T, env *testfw.Env, g *oracle.Graph[int64], d int) int {
	t.Helper()
	compared := 0
	want := func(what string, h *oracle.Graph[int64], d int) {
		t.Helper()
		if err := judgeDiameter(d, diameter(h.CSR(t).BuildSymmetric())); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		compared++
	}
	wide, _ := g.Interleave(env.Rand(), 2, 3)
	want("isolated nodes and ghost slots", wide, d)
	want("parallel arcs", g.Duplicate(2), d)
	want("reversal", g.Reverse(), d)
	if len(g.Arcs) == 0 {
		return compared
	}
	// A component of larger ids has a larger diameter and must not count.
	line := &oracle.Graph[int64]{N: d + 3}
	for v := range line.N - 1 {
		line.Arcs = append(line.Arcs, oracle.Arc[int64]{From: graph.NodeID(v), To: graph.NodeID(v + 1)})
	}
	want("a second component", g.Union(line), d)

	ecc := oracle.Eccentricities(g)
	radius, centre := d, slices.Index(ecc, d)
	for v, e := range ecc {
		if e >= 0 && e < radius {
			radius, centre = e, v
		}
	}
	pendant := func(at int) *oracle.Graph[int64] {
		return g.Append(1, 0).WithArcs(oracle.Arc[int64]{From: graph.NodeID(at), To: graph.NodeID(g.N)})
	}
	want("a pendant on a peripheral vertex", pendant(slices.Index(ecc, d)), d+1)
	want("a pendant on a central vertex", pendant(centre), max(d, radius+1))
	return compared
}

// checkCancelled cancels a run at every step-th poll of its context and verifies
// the reported bounds against the diameter d; the first poll precedes the first
// sweep and reports nothing. It returns the number of cancelled runs.
func checkCancelled(t *testing.T, sym *csr.CSR[int64], d, step int) int {
	t.Helper()
	full := oracle.NewPollContext(0)
	if _, err := wrap(search.DiameterCtx(full, sym)); err != nil {
		t.Errorf("the run without cancellation failed: %v", err)
	}
	runs := 0
	for at := 1; at <= full.Polls(); at += step {
		got, err := wrap(search.DiameterCtx(oracle.NewPollContext(at), sym))
		if !errors.Is(err, context.Canceled) || got.Exact {
			t.Errorf("cancelled at poll %d: %+v, error %v, want context.Canceled and exact false", at, got, err)
		}
		if at == 1 && got != (outcome{}) {
			t.Errorf("cancelled before the first sweep: %+v, want 0, 0, false", got)
		} else if at > 1 {
			if err := oracle.CheckDiameterBounds(got.Lo, got.Hi, got.Exact, d); err != nil {
				t.Errorf("cancelled at poll %d: %v", at, err)
			}
		}
		runs++
	}
	return runs
}

// TestDiameterBatched covers components of 1024 vertices or more, whose sweeps
// run in batches of GOMAXPROCS workers: the result must be that of one worker
// and of the reference. A cycle prunes no candidate; the others prune most.
func TestDiameterBatched(t *testing.T) {
	testfw.Begin(t)
	const n = 1100
	cycle := func(*testfw.Env) *oracle.Graph[int64] {
		g := &oracle.Graph[int64]{N: n}
		for v := range n {
			g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: graph.NodeID(v), To: graph.NodeID((v + 1) % n)})
		}
		return g
	}
	random := func(d oracle.Domain, degree float64) func(env *testfw.Env) *oracle.Graph[int64] {
		return func(env *testfw.Env) *oracle.Graph[int64] {
			return oracle.Generate[int64](env.Rand(), d, oracle.Spec{N: n, AvgDegree: degree})
		}
	}
	for name, input := range map[string]func(env *testfw.Env) *oracle.Graph[int64]{
		"cycle": cycle, "tree": random(oracle.DomainSparse, 0), "random": random(oracle.DomainCyc, 0.3),
	} {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			g := input(env)
			sym := g.CSR(t).BuildSymmetric()
			d := oracle.Diameter(g)
			for _, procs := range []int{1, 2, 8} {
				env.SetGOMAXPROCS(procs)
				if err := judgeDiameter(d, diameter(sym)); err != nil {
					t.Errorf("GOMAXPROCS=%d: %v", procs, err)
				}
			}
			if cancelled := checkCancelled(t, sym, d, 17); cancelled < 1 {
				t.Error("no run was cancelled")
			}
		})
	}
}
