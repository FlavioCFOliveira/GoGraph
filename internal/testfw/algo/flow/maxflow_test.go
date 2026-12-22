package flow_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search/flow"
)

func network(n *oracle.Network) *flow.Network {
	g := flow.NewNetwork(n.N)
	for _, e := range n.Edges {
		g.AddEdge(e.From, e.To, e.Cap)
	}
	return g
}

func costNetwork(n *oracle.Network) *flow.CostNetwork {
	g := flow.NewCostNetwork(n.N)
	for _, e := range n.Edges {
		g.AddCostEdge(e.From, e.To, e.Cap, e.Cost)
	}
	return g
}

// algorithm is one maximum flow algorithm; each call builds its own network.
type algorithm struct {
	name  string
	ctx   func(ctx context.Context, n *oracle.Network) (int, error)
	plain func(n *oracle.Network) int
}

func algorithms() []algorithm {
	bind := func(name string, ctx func(context.Context, *flow.Network, int, int) (int, error), plain func(*flow.Network, int, int) int) algorithm {
		return algorithm{
			name:  name,
			ctx:   func(c context.Context, n *oracle.Network) (int, error) { return ctx(c, network(n), n.Src, n.Sink) },
			plain: func(n *oracle.Network) int { return plain(network(n), n.Src, n.Sink) },
		}
	}
	return []algorithm{
		bind("MaxFlow", flow.MaxFlowCtx, flow.MaxFlow),
		bind("EdmondsKarp", flow.EdmondsKarpCtx, flow.EdmondsKarp),
		bind("PushRelabelMaxFlow", flow.PushRelabelMaxFlowCtx, flow.PushRelabelMaxFlow),
		{
			name: "MinCostMaxFlow",
			ctx: func(c context.Context, n *oracle.Network) (int, error) {
				v, _, err := flow.MinCostMaxFlowCtx(c, costNetwork(n), n.Src, n.Sink)
				return v, err
			},
			plain: func(n *oracle.Network) int { v, _ := flow.MinCostMaxFlow(costNetwork(n), n.Src, n.Sink); return v },
		},
	}
}

// requireValue checks that every algorithm, in both forms, returns want.
func requireValue(t *testing.T, what string, n *oracle.Network, want int) {
	t.Helper()
	for _, a := range algorithms() {
		got, err := a.ctx(context.Background(), n)
		if err != nil || got != want {
			t.Fatalf("%s: %sCtx = %d, %v, want %d\n%+v", what, a.name, got, err, want, *n)
		}
		if got := a.plain(n); got != want {
			t.Fatalf("%s: %s = %d, want %d\n%+v", what, a.name, got, want, *n)
		}
	}
}

// bipartite is a random unit-capacity assignment network, source and sink joined
// to the two sides of 3 to 5 vertices: every shortest augmenting path has three
// arcs, and a greedy choice of them must often be undone through residual arcs,
// which random networks seldom need.
func bipartite(r *rand.Rand) *oracle.Network {
	k := 3 + r.IntN(3)
	n := &oracle.Network{N: 2*k + 2, Src: 2 * k, Sink: 2*k + 1}
	for i := range k {
		n.Edges = append(n.Edges, oracle.FlowEdge{From: n.Src, To: i, Cap: 1}, oracle.FlowEdge{From: k + i, To: n.Sink, Cap: 1})
		for range 1 + r.IntN(3) {
			n.Edges = append(n.Edges, oracle.FlowEdge{From: i, To: k + r.IntN(k), Cap: 1, Cost: r.IntN(9)})
		}
	}
	return n
}

// TestMaxFlowOracle compares every algorithm with the exhaustive minimum cut and
// with an independent maximum flow, and on larger networks with the latter.
func TestMaxFlowOracle(t *testing.T) {
	r := testfw.Begin(t).Rand()
	small, large, positive := testfw.AtLeast(r, 120), testfw.AtLeast(r, 30), 0
	for i := range small {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 2 + r.IntN(10), Simple: i%4 == 0, MaxCap: []int{1, 20, 1 << 40}[i%3]})
		if i%3 == 0 {
			n = bipartite(r)
		}
		want := oracle.MinCut(n)
		if ref, _ := oracle.MaxFlow(n); ref != want {
			t.Fatalf("the references disagree: minimum cut %d, maximum flow %d\n%+v", want, ref, *n)
		}
		requireValue(t, "small network", n, want)
		if want > 0 {
			positive++
		}
	}
	for range large {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 20 + r.IntN(30), Edges: 60 + r.IntN(200)})
		want, _ := oracle.MaxFlow(n)
		requireValue(t, "large network", n, want)
	}
	t.Logf("compared %d small networks (%d with a positive flow) and %d large ones, 4 algorithms in 2 forms each", small, positive, large)
	if positive == 0 {
		t.Error("every network had an empty flow")
	}
}

// TestMaxFlowMetamorphic checks the relations between the values of a network
// and of its transformations.
func TestMaxFlowMetamorphic(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for range testfw.AtLeast(r, 40) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 3 + r.IntN(12)})
		value, err := flow.MaxFlowCtx(t.Context(), network(n), n.Src, n.Sink)
		if err != nil {
			t.Fatal(err)
		}
		k := 2 + r.IntN(1000)
		requireValue(t, "capacities scaled", n.MapEdges(func(e oracle.FlowEdge) oracle.FlowEdge { e.Cap *= k; return e }), k*value)
		requireValue(t, "reversed", n.Reverse(), value)

		merged, useful := *n, *n
		merged.Edges, useful.Edges = nil, nil
		at := map[[2]int]int{}
		for _, e := range n.Edges {
			if i, ok := at[[2]int{e.From, e.To}]; ok {
				merged.Edges[i].Cap += e.Cap
			} else {
				at[[2]int{e.From, e.To}] = len(merged.Edges)
				merged.Edges = append(merged.Edges, e)
			}
			if e.To != n.Src && e.From != n.Sink {
				useful.Edges = append(useful.Edges, e)
			}
		}
		requireValue(t, "parallel arcs merged", &merged, value)
		requireValue(t, "without arcs into the source and out of the sink", &useful, value)
	}
}

// TestMaxFlowGoldens compares every algorithm with networkx.
func TestMaxFlowGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "maxflow")
	for _, f := range files {
		requireValue(t, f.ID(), f.Network(), f.Values.Int(t, "value"))
	}
	t.Logf("compared %d goldens", len(files))
}

// TestMaxFlowRefusals checks the endpoint and capacity errors, which the plain
// form reports as 0, and that the bound itself is accepted.
func TestMaxFlowRefusals(t *testing.T) {
	testfw.Begin(t)
	refuse := func(name string, n *oracle.Network, want error) {
		t.Helper()
		for _, a := range algorithms() {
			if got, err := a.ctx(context.Background(), n); got != 0 || !errors.Is(err, want) {
				t.Errorf("%s: %sCtx = %d, %v, want 0 and %v", name, a.name, got, err, want)
			}
			if got := a.plain(n); got != 0 {
				t.Errorf("%s: %s = %d, want 0", name, a.name, got)
			}
		}
	}
	base := oracle.Network{N: 3, Src: 0, Sink: 2, Edges: []oracle.FlowEdge{{From: 0, To: 1, Cap: 4}, {From: 1, To: 2, Cap: 3}}}
	requireValue(t, "valid network", &base, 3)
	for _, e := range []struct {
		name      string
		src, sink int
	}{{"source is sink", 1, 1}, {"negative source", -1, 2}, {"source out of range", 3, 2}, {"negative sink", 0, -1}, {"sink out of range", 0, 3}} {
		n := base
		n.Src, n.Sink = e.src, e.sink
		refuse(e.name, &n, flow.ErrInvalidEndpoints)
	}
	refuse("no vertex", &oracle.Network{}, flow.ErrInvalidEndpoints)
	for _, e := range []oracle.FlowEdge{{From: -1, To: 1, Cap: 1}, {From: 3, To: 1, Cap: 1}, {From: 1, To: -1, Cap: 1}, {From: 1, To: 3, Cap: 1}} {
		n := base
		n.Edges = append([]oracle.FlowEdge{e}, base.Edges...) // the valid edges added later do not clear the error
		refuse("edge endpoint out of range", &n, flow.ErrInvalidEndpoints)
	}
	overflow, fits := 0, 0
	for _, c := range oracle.CapacityCases() {
		if c.Overflow {
			overflow++
			refuse(c.Name, c.Net, flow.ErrCapacityOverflow)
		} else {
			fits++
			requireValue(t, c.Name, c.Net, c.Value)
		}
	}
	if overflow == 0 || fits == 0 {
		t.Errorf("%d overflowing and %d fitting capacity cases, want both", overflow, fits)
	}
}

// routes is k arc-disjoint routes of two unit arcs from 0 to 1.
func routes(k int) *oracle.Network {
	n := &oracle.Network{N: k + 2, Src: 0, Sink: 1}
	for i := range k {
		n.Edges = append(n.Edges, oracle.FlowEdge{From: 0, To: i + 2, Cap: 1, Cost: i}, oracle.FlowEdge{From: i + 2, To: 1, Cap: 1})
	}
	return n
}

// pipeline is a path of n vertices.
func pipeline(n int) *oracle.Network {
	p := &oracle.Network{N: n, Src: 0, Sink: n - 1}
	for i := range n - 1 {
		p.Edges = append(p.Edges, oracle.FlowEdge{From: i, To: i + 1, Cap: 5})
	}
	return p
}

// TestMaxFlowCancellation checks the documented granularity and that a cancelled
// run reports a lower bound of the value.
func TestMaxFlowCancellation(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for _, a := range algorithms() {
		run := func(n *oracle.Network) func(context.Context) error {
			return func(ctx context.Context) error { _, err := a.ctx(ctx, n); return err }
		}
		(&oracle.Errors{Name: a.name + "Ctx", Ctx: run(routes(3))}).Check(t)
		const k, deep = 20, 10_000
		switch a.name {
		case "MaxFlow":
			// One phase and the one that finds no route left; the depth-first
			// search pushes every vertex of a pipeline once.
			oracle.CheckPolls(t, 2+deep/oracle.GranularityOf("dinic").Steps, run(pipeline(deep)))
		case "PushRelabelMaxFlow":
			// Every inner vertex is popped once and discharged in at least
			// two steps, a relabel and a push.
			oracle.CheckPolls(t, 3*(deep-2)/oracle.GranularityOf("push-relabel").Steps, run(pipeline(deep)))
		default: // one check per augmenting path, and the last search
			oracle.CheckPolls(t, k+1, run(routes(k)))
		}
	}
	partial := 0
	for range testfw.AtLeast(r, 25) {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 6 + r.IntN(8), Edges: 40, MaxCost: 9})
		value, _ := oracle.MaxFlow(n)
		for _, a := range algorithms() {
			for at := 1; ; at++ {
				got, err := a.ctx(oracle.NewPollContext(at), n)
				if err == nil {
					break
				}
				if !errors.Is(err, context.Canceled) || got < 0 || got > value {
					t.Fatalf("%sCtx cancelled at poll %d: %d, %v, want a value in [0, %d] and context.Canceled\n%+v", a.name, at, got, err, value, *n)
				}
				if got > 0 {
					partial++
				}
			}
		}
	}
	t.Logf("%d cancelled runs reported a positive partial flow", partial)
	if partial == 0 {
		t.Error("no cancelled run reported a positive partial flow")
	}
}

// TestDinicPollsInsidePhase checks that one phase of many short augmenting paths
// polls its context: the godoc of MaxFlowCtx promises a check every 4096 steps
// of the depth-first search, so that latency stays bounded on a network whose
// phases dominate the time.
func TestDinicPollsInsidePhase(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3814: MaxFlowCtx restarts its step count at every augmenting path")
	const k = 5000 // three vertices are pushed per route
	oracle.CheckPolls(t, 2+3*k/oracle.GranularityOf("dinic").Steps, func(ctx context.Context) error {
		n := routes(k)
		_, err := flow.MaxFlowCtx(ctx, network(n), n.Src, n.Sink)
		return err
	})
}
