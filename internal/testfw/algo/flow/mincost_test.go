package flow_test

import (
	"context"
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search/flow"
)

// requireCost checks the value and the cost both forms return.
func requireCost(t *testing.T, what string, n *oracle.Network, value, cost int) {
	t.Helper()
	v, c, err := flow.MinCostMaxFlowCtx(context.Background(), costNetwork(n), n.Src, n.Sink)
	if err != nil || v != value || c != cost {
		t.Fatalf("%s: MinCostMaxFlowCtx = %d at cost %d, %v, want %d at %d\n%+v", what, v, c, err, value, cost, *n)
	}
	if v, c := flow.MinCostMaxFlow(costNetwork(n), n.Src, n.Sink); v != value || c != cost {
		t.Fatalf("%s: MinCostMaxFlow = %d at cost %d, want %d at %d\n%+v", what, v, c, value, cost, *n)
	}
}

// requireNegativeCycle checks that both forms refuse n.
func requireNegativeCycle(t *testing.T, n *oracle.Network) {
	t.Helper()
	v, c, err := flow.MinCostMaxFlowCtx(context.Background(), costNetwork(n), n.Src, n.Sink)
	if v != 0 || c != 0 || !errors.Is(err, flow.ErrNegativeCycle) {
		t.Fatalf("MinCostMaxFlowCtx = %d at cost %d, %v, want ErrNegativeCycle\n%+v", v, c, err, *n)
	}
	if v, c := flow.MinCostMaxFlow(costNetwork(n), n.Src, n.Sink); v != 0 || c != 0 {
		t.Fatalf("MinCostMaxFlow = %d at cost %d on a negative cycle, want 0 at 0\n%+v", v, c, *n)
	}
}

// TestMinCostFlowOracle compares the value and the cost with the reference on
// networks without a negative cycle, and the refusal on arbitrary costs.
func TestMinCostFlowOracle(t *testing.T) {
	r := testfw.Begin(t).Rand()
	nets, priced, negative := testfw.AtLeast(r, 150), 0, 0
	for i := range nets {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 2 + r.IntN(11), MaxCost: 1 + r.IntN(30), NegativeCosts: i%2 == 0})
		if i%2 == 0 {
			// A potential at the sink makes whole paths, and totals, negative.
			h := r.IntN(60)
			n = n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge {
				if e.To == n.Sink {
					e.Cost -= h
				}
				if e.From == n.Sink {
					e.Cost += h
				}
				return e
			})
		}
		if i%5 == 0 {
			n = bipartite(r)
		}
		value, cost, ok := oracle.MinCostFlow(n)
		if !ok {
			t.Fatalf("the generator drew a negative cycle\n%+v", *n)
		}
		requireCost(t, "random network", n, value, cost)
		if cost != 0 {
			priced++
		}
		if cost < 0 {
			negative++
		}
	}
	refused, free := 0, 0
	for range testfw.AtLeast(r, 80) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 3 + r.IntN(6)})
		n = n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge { e.Cost = r.IntN(24) - 4; return e })
		if value, cost, ok := oracle.MinCostFlow(n); ok {
			free++
			requireCost(t, "arbitrary costs", n, value, cost)
		} else {
			refused++
			requireNegativeCycle(t, n)
		}
	}
	t.Logf("compared %d networks (%d with a cost, %d with a negative one); arbitrary costs: %d solved, %d refused", nets, priced, negative, free, refused)
	if priced == 0 || negative == 0 || refused == 0 || free == 0 {
		t.Errorf("vacuous: %d priced, %d negative, %d refused, %d solved", priced, negative, refused, free)
	}
}

// TestMinCostFlowMetamorphic checks the relations between the answers on a
// network and on its transformations.
func TestMinCostFlowMetamorphic(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for i := range testfw.AtLeast(r, 60) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 3 + r.IntN(8), MaxCost: 20, NegativeCosts: i%2 == 0})
		value, cost, err := flow.MinCostMaxFlowCtx(t.Context(), costNetwork(n), n.Src, n.Sink)
		if err != nil {
			t.Fatalf("%v\n%+v", err, *n)
		}
		k := 2 + r.IntN(50)
		requireCost(t, "costs scaled", n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge { e.Cost *= k; return e }), value, k*cost)
		requireCost(t, "capacities scaled", n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge { e.Cap *= k; return e }), k*value, k*cost)
		requireCost(t, "reversed", n.Reverse(), value, cost)
		// Node potentials change the cost of every source–sink path alike.
		p := make([]int, n.N)
		for v := range p {
			p[v] = r.IntN(41) - 20
		}
		requireCost(t, "costs shifted by potentials", n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge {
			e.Cost += p[e.From] - p[e.To]
			return e
		}), value, cost+value*(p[n.Src]-p[n.Sink]))
	}
}

// TestMinCostFlowGoldens compares the value and the cost with the linear
// programme solved by scipy.
func TestMinCostFlowGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "mincostflow")
	for _, f := range files {
		requireCost(t, f.ID(), f.Network(), f.Values.Int(t, "value"), f.Values.Int(t, "cost"))
	}
	t.Logf("compared %d goldens", len(files))
}

// TestMinCostFlowUnreachableNegativeCycle pins the current behaviour on a
// negative cycle the source cannot reach: it is ignored, although saturating it
// would lower the cost. The godoc promises a refusal only for a reachable cycle.
func TestMinCostFlowUnreachableNegativeCycle(t *testing.T) {
	testfw.Begin(t)
	n := &oracle.Network{N: 4, Src: 0, Sink: 1, Edges: []oracle.FlowEdge{
		{From: 0, To: 1, Cap: 2, Cost: 3}, {From: 2, To: 3, Cap: 1, Cost: -5}, {From: 3, To: 2, Cap: 1, Cost: 1}, {From: 3, To: 1, Cap: 1, Cost: 1},
	}}
	requireCost(t, "unreachable negative cycle", n, 2, 6)
	n.Edges = append(n.Edges, oracle.FlowEdge{From: 0, To: 2, Cap: 0})
	requireCost(t, "cycle behind an arc without capacity", n, 2, 6)
	n.Edges = append(n.Edges, oracle.FlowEdge{From: 0, To: 2, Cap: 1})
	requireNegativeCycle(t, n)
}

// TestMinCostFlowErrors checks the documented cost bound on both sides, the
// order of cancellation and refusal, and that the potentials' bootstrap polls.
func TestMinCostFlowErrors(t *testing.T) {
	testfw.Begin(t)
	arc := func(capacity, cost int) *oracle.Network {
		return &oracle.Network{N: 2, Src: 0, Sink: 1, Edges: []oracle.FlowEdge{{From: 0, To: 1, Cap: capacity, Cost: cost}}}
	}
	requireCost(t, "cost product within the bound", arc(1<<20, 1<<42), 1<<20, 1<<62)
	requireCost(t, "negative cost product within the bound", arc(1<<20, -1<<42), 1<<20, -1<<62)
	cycle := &oracle.Network{N: 3, Src: 0, Sink: 2, Edges: []oracle.FlowEdge{{From: 0, To: 1, Cap: 1, Cost: -2}, {From: 1, To: 0, Cap: 1, Cost: 1}, {From: 1, To: 2, Cap: 1}}}
	run := func(n *oracle.Network) func(context.Context) error {
		return func(ctx context.Context) error {
			_, _, err := flow.MinCostMaxFlowCtx(ctx, costNetwork(n), n.Src, n.Sink)
			return err
		}
	}
	(&oracle.Errors{
		Name: "MinCostMaxFlowCtx", Ctx: run(arc(1, 1)), Terminal: run(cycle), TerminalErr: flow.ErrNegativeCycle,
		Refused: []oracle.Refusal{
			{Name: "cost product at 2^63", Want: flow.ErrCapacityOverflow, Run: func() error { return run(arc(2, 1<<62))(t.Context()) }},
			{Name: "negative cost product below -2^63", Want: flow.ErrCapacityOverflow, Run: func() error { return run(arc(4, -1<<62))(t.Context()) }},
			{Name: "product beyond 128-bit low word", Want: flow.ErrCapacityOverflow, Run: func() error { return run(arc(1<<61, 1<<61))(t.Context()) }},
		},
	}).Check(t)
	// Arcs inserted from the sink backwards take one relaxation pass each.
	const n = 12
	back := &oracle.Network{N: n, Src: n - 1, Sink: 0}
	for v := range n - 1 {
		back.Edges = append(back.Edges, oracle.FlowEdge{From: v + 1, To: v, Cap: 1, Cost: -1})
	}
	requireCost(t, "backward path", back, 1, 1-n)
	// The bootstrap checks each of its n−1 passes, the main loop its two.
	oracle.CheckPolls(t, n-1+2, run(back))
}

// requireExact runs both forms on a network whose minimum cost is cost, any
// magnitude, and requires the exact answer when cost fits int64 and
// ErrCapacityOverflow otherwise. It reports whether it fits.
func requireExact(t *testing.T, what string, n *oracle.Network, value int, cost *big.Int) bool {
	t.Helper()
	if cost.IsInt64() {
		requireCost(t, what, n, value, int(cost.Int64()))
		return true
	}
	v, c, err := flow.MinCostMaxFlowCtx(context.Background(), costNetwork(n), n.Src, n.Sink)
	if v != 0 || c != 0 || !errors.Is(err, flow.ErrCapacityOverflow) {
		t.Fatalf("%s: MinCostMaxFlowCtx = %d at cost %d, %v, want ErrCapacityOverflow for a cost of %v\n%+v", what, v, c, err, cost, *n)
	}
	if v, c := flow.MinCostMaxFlow(costNetwork(n), n.Src, n.Sink); v != 0 || c != 0 {
		t.Fatalf("%s: MinCostMaxFlow = %d at cost %d, want 0 at 0 for a cost of %v\n%+v", what, v, c, cost, *n)
	}
	return false
}

// TestMinCostFlowExtremeCosts checks costs up to both ends of the int range:
// the answer is exact when it fits int64 and refused with ErrCapacityOverflow
// otherwise, never silently wrong.
func TestMinCostFlowExtremeCosts(t *testing.T) {
	testfw.Begin(t)
	path := func(capacity int, costs ...int) *oracle.Network {
		n := &oracle.Network{N: len(costs) + 1, Src: 0, Sink: len(costs)}
		for i, c := range costs {
			n.Edges = append(n.Edges, oracle.FlowEdge{From: i, To: i + 1, Cap: capacity, Cost: c})
		}
		return n
	}
	with := func(n *oracle.Network, vertices int, extra ...oracle.FlowEdge) *oracle.Network {
		n.N += vertices
		n.Edges = append(n.Edges, extra...)
		return n
	}
	const e60, e61, e62 = 1 << 60, 1 << 61, 1 << 62
	for _, c := range []struct {
		name  string
		net   *oracle.Network
		value int
		cost  int
		over  bool // the cost does not fit int64
	}{
		{name: "one arc of 2^62", net: path(1, e62), value: 1, cost: e62},
		{name: "one arc at the largest int", net: path(1, math.MaxInt), value: 1, cost: math.MaxInt},
		{name: "one arc at the smallest int", net: path(1, math.MinInt), value: 1, cost: math.MinInt},
		{name: "three arcs of 2^61", net: path(1, e61, e61, e61), value: 1, cost: 3 * e61},
		{name: "seven arcs just above 2^60", net: path(1, e60+1, e60+1, e60+1, e60+1, e60+1, e60+1, e60+1), value: 1, cost: 7 * (e60 + 1)},
		{name: "seven arcs below -2^60", net: path(1, -e60-1, -e60-1, -e60-1, -e60-1, -e60-1, -e60-1, -e60-1), value: 1, cost: -7 * (e60 + 1)},
		{name: "extremes that cancel", net: path(1, math.MaxInt, math.MaxInt, math.MinInt, math.MinInt), value: 1, cost: -2},
		{name: "seven units of 2^60", net: path(7, e60), value: 7, cost: 7 * e60},
		{name: "four arcs of 2^61", net: path(1, e61, e61, e61, e61), over: true},
		{name: "five arcs of -2^61", net: path(1, -e61, -e61, -e61, -e61, -e61), over: true},
		{name: "two units at the smallest int", net: path(2, math.MinInt), over: true},
		{name: "eight units of 2^60", net: path(8, e60), over: true},
		{name: "eight units of 2^60 on eight arcs", net: path(1, e60, e60, e60, e60, e60, e60, e60, e60), over: true},
		{
			name: "dead end beyond the range", value: 3, cost: 6,
			net: with(path(3, 1, 1), 2, oracle.FlowEdge{From: 0, To: 3, Cap: 1, Cost: math.MaxInt}, oracle.FlowEdge{From: 3, To: 4, Cap: 1, Cost: math.MaxInt}),
		},
		{
			name: "capacity far above the flow", value: 1, cost: 2 * (1 << 40),
			net: with(path(1, 1<<40, 1<<40), 0, oracle.FlowEdge{From: 0, To: 1, Cap: 1 << 40, Cost: 1 << 41}),
		},
		{
			// The cheap unit leaves the range downwards, the dear one returns.
			name: "a partial cost below the range", value: 2, cost: -4,
			net: with(path(1, math.MinInt, -2), 1, oracle.FlowEdge{From: 0, To: 3, Cap: 1, Cost: math.MaxInt}, oracle.FlowEdge{From: 3, To: 2, Cap: 1, Cost: -1}),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := big.NewInt(int64(c.cost))
			if c.over {
				want.Lsh(big.NewInt(1), 63)
			}
			requireExact(t, c.name, c.net, c.value, want)
		})
	}
	cycle := &oracle.Network{N: 3, Src: 0, Sink: 2, Edges: []oracle.FlowEdge{{From: 0, To: 1, Cap: 1, Cost: -e62}, {From: 1, To: 0, Cap: 1, Cost: e61}, {From: 1, To: 2, Cap: 1}}}
	requireNegativeCycle(t, cycle)
	loop := path(1, 1, 1)
	for range 40 { // 40·2^59 leaves the range within one pass
		loop.Edges = append(loop.Edges, oracle.FlowEdge{From: 0, To: 0, Cap: 1, Cost: -1 << 59})
	}
	requireNegativeCycle(t, loop)
}

// TestMinCostFlowScaledToTheRange scales the costs of random networks until the
// answers straddle the int range, so runs start in either arithmetic of the
// implementation and change from one to the other at any augmentation. The
// reference solves the unscaled network.
func TestMinCostFlowScaledToTheRange(t *testing.T) {
	r := testfw.Begin(t).Rand()
	fit, over, partial := 0, 0, 0
	for i := range testfw.AtLeast(r, 200) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 3 + r.IntN(8), MaxCap: 1 + r.IntN(4), MaxCost: 6, NegativeCosts: i%2 == 0})
		if i%3 == 0 {
			n = bipartite(r)
		}
		value, cost, ok := oracle.MinCostFlow(n)
		if !ok {
			t.Fatalf("the generator drew a negative cycle\n%+v", *n)
		}
		// The scaled total falls between a quarter of the range and one and
		// a half times it. Costs are at most 8 in magnitude.
		k := math.MaxInt / 8
		if q := math.MaxInt / max(cost, -cost, 1); q/4 < k {
			k = min(k, q/4+r.IntN(q/4*5))
		}
		scaled := n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge { e.Cost *= k; return e })
		want := new(big.Int).Mul(big.NewInt(int64(cost)), big.NewInt(int64(k)))
		if !requireExact(t, "scaled costs", scaled, value, want) {
			over++
			continue
		}
		if cost != 0 {
			fit++
		}
		for at := 1; i%4 == 0; at++ {
			v, _, err := flow.MinCostMaxFlowCtx(oracle.NewPollContext(at), costNetwork(scaled), n.Src, n.Sink)
			if err == nil {
				break
			}
			if !errors.Is(err, context.Canceled) || v < 0 || v > value {
				t.Fatalf("cancelled at poll %d: %d, %v, want a flow in [0, %d] and context.Canceled\n%+v", at, v, err, value, *scaled)
			}
			partial++
		}
	}
	t.Logf("%d costs fit, %d do not, %d runs cancelled", fit, over, partial)
	if fit == 0 || over == 0 || partial == 0 {
		t.Errorf("vacuous: %d costs fit, %d do not, %d runs cancelled", fit, over, partial)
	}
}
