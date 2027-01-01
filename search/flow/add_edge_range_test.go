package flow

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestFlowAddEdgeOutOfRange is the regression test of rmp #3632: an edge
// endpoint outside [0, N()) given to AddEdge or AddCostEdge never panics; it
// makes every flow entry point over the network report ErrInvalidEndpoints
// (Ctx forms) or its zero result (simple forms), while valid networks keep
// their results.
func TestFlowAddEdgeOutOfRange(t *testing.T) {
	_ = testfw.Begin(t)
	ctx := context.Background()
	maxFlows := []struct {
		name   string
		simple func(*Network, int, int) int
		ctx    func(context.Context, *Network, int, int) (int, error)
	}{
		{"MaxFlow", MaxFlow, MaxFlowCtx},
		{"EdmondsKarp", EdmondsKarp, EdmondsKarpCtx},
		{"PushRelabelMaxFlow", PushRelabelMaxFlow, PushRelabelMaxFlowCtx},
	}
	bad := []struct {
		name     string
		src, dst int
	}{
		{"dst >= n", 0, 5},
		{"src < 0", -1, 1},
	}
	// build returns the 3-node network 0->1 (cap 2), 1->2 (cap 3) and, when
	// e is not nil, the out-of-range edge e added between the valid ones.
	build := func(e *[2]int) *Network {
		g := NewNetwork(3)
		g.AddEdge(0, 1, 2)
		if e != nil {
			g.AddEdge(e[0], e[1], 1)
		}
		g.AddEdge(1, 2, 3)
		return g
	}
	buildCost := func(e *[2]int) *CostNetwork {
		g := NewCostNetwork(3)
		g.AddCostEdge(0, 1, 2, 1)
		if e != nil {
			g.AddCostEdge(e[0], e[1], 1, 1)
		}
		g.AddCostEdge(1, 2, 3, 1)
		return g
	}
	for _, b := range bad {
		e := &[2]int{b.src, b.dst}
		for _, a := range maxFlows {
			t.Run(b.name+"/"+a.name, func(t *testing.T) {
				if got, err := a.ctx(ctx, build(e), 0, 2); !errors.Is(err, ErrInvalidEndpoints) || got != 0 {
					t.Fatalf("%sCtx = (%d, %v), want (0, ErrInvalidEndpoints)", a.name, got, err)
				}
				if got := a.simple(build(e), 0, 2); got != 0 {
					t.Fatalf("%s = %d, want 0", a.name, got)
				}
			})
		}
		t.Run(b.name+"/MinCostMaxFlow", func(t *testing.T) {
			if f, c, err := MinCostMaxFlowCtx(ctx, buildCost(e), 0, 2); !errors.Is(err, ErrInvalidEndpoints) || f != 0 || c != 0 {
				t.Fatalf("MinCostMaxFlowCtx = (%d, %d, %v), want (0, 0, ErrInvalidEndpoints)", f, c, err)
			}
			if f, c := MinCostMaxFlow(buildCost(e), 0, 2); f != 0 || c != 0 {
				t.Fatalf("MinCostMaxFlow = (%d, %d), want (0, 0)", f, c)
			}
		})
	}
	t.Run("valid networks", func(t *testing.T) {
		for _, a := range maxFlows {
			if got, err := a.ctx(ctx, build(nil), 0, 2); err != nil || got != 2 {
				t.Fatalf("%sCtx = (%d, %v), want (2, nil)", a.name, got, err)
			}
			if got := a.simple(build(nil), 0, 2); got != 2 {
				t.Fatalf("%s = %d, want 2", a.name, got)
			}
		}
		if f, c, err := MinCostMaxFlowCtx(ctx, buildCost(nil), 0, 2); err != nil || f != 2 || c != 4 {
			t.Fatalf("MinCostMaxFlowCtx = (%d, %d, %v), want (2, 4, nil)", f, c, err)
		}
		if f, c := MinCostMaxFlow(buildCost(nil), 0, 2); f != 2 || c != 4 {
			t.Fatalf("MinCostMaxFlow = (%d, %d), want (2, 4)", f, c)
		}
	})
}
