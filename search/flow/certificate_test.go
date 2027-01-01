package flow_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search/flow"
)

// carried returns the flow each edge of n carries, read from the residual
// network g that a run on n left behind.
func carried(n *oracle.Network, g *flow.Network) []int {
	f := flow.ResidualCapacities(g)
	for i, e := range n.Edges {
		f[i] = e.Cap - f[i]
	}
	return f
}

func build(n *oracle.Network) *flow.Network {
	g := flow.NewNetwork(n.N)
	for _, e := range n.Edges {
		g.AddEdge(e.From, e.To, e.Cap)
	}
	return g
}

// checkPreflow verifies the state push–relabel ends in. It stops once no excess
// can reach the sink, so excess may stay at inner vertices: a maximum preflow,
// whose value equals the maximum flow (Goldberg and Tarjan, JACM 35(4), 1988,
// §3). Every edge respects its capacity, no vertex but the source sends more
// than it receives, the sink receives value, and the vertices that reach the
// sink in the residual graph lie behind a source–sink cut of capacity value.
func checkPreflow(n *oracle.Network, f []int, value int) error {
	excess := make([]int, n.N)
	for i, e := range n.Edges {
		if f[i] < 0 || f[i] > e.Cap {
			return fmt.Errorf("edge %d (%d→%d) carries %d of capacity %d", i, e.From, e.To, f[i], e.Cap)
		}
		excess[e.From] -= f[i]
		excess[e.To] += f[i]
	}
	for v, x := range excess {
		if v != n.Src && x < 0 {
			return fmt.Errorf("vertex %d has excess %d", v, x)
		}
	}
	if excess[n.Sink] != value {
		return fmt.Errorf("the sink receives %d, reported %d", excess[n.Sink], value)
	}
	behind := make([]bool, n.N) // vertices with a residual path to the sink
	behind[n.Sink] = true
	for grown := true; grown; {
		grown = false
		for i, e := range n.Edges {
			if behind[e.To] && !behind[e.From] && f[i] < e.Cap {
				behind[e.From], grown = true, true
			}
			if behind[e.From] && !behind[e.To] && f[i] > 0 {
				behind[e.To], grown = true, true
			}
		}
	}
	if behind[n.Src] {
		return fmt.Errorf("the preflow of value %d is not maximum: an augmenting path exists", value)
	}
	cut := 0
	for _, e := range n.Edges {
		if !behind[e.From] && behind[e.To] {
			cut += e.Cap
		}
	}
	if cut != value {
		return fmt.Errorf("the cut before the sink has capacity %d, reported value %d", cut, value)
	}
	return nil
}

// judged is an algorithm and the certificate of the residual network it leaves.
type judged struct {
	name  string
	run   func(n *oracle.Network) (f []int, value, cost int, err error)
	check func(n *oracle.Network, f []int, value, cost int) error
}

func judgedAlgorithms(t *testing.T) []judged {
	t.Helper()
	maxFlow := func(run func(*flow.Network, int, int) (int, error)) func(*oracle.Network) ([]int, int, int, error) {
		return func(n *oracle.Network) ([]int, int, int, error) {
			g := build(n)
			value, err := run(g, n.Src, n.Sink)
			return carried(n, g), value, 0, err
		}
	}
	checkFlow := func(n *oracle.Network, f []int, value, _ int) error { return oracle.CheckFlow(n, f, value) }
	return []judged{
		{"MaxFlowCtx", maxFlow(func(g *flow.Network, s, d int) (int, error) { return flow.MaxFlowCtx(t.Context(), g, s, d) }), checkFlow},
		{"EdmondsKarpCtx", maxFlow(func(g *flow.Network, s, d int) (int, error) { return flow.EdmondsKarpCtx(t.Context(), g, s, d) }), checkFlow},
		{
			"PushRelabelMaxFlowCtx", maxFlow(func(g *flow.Network, s, d int) (int, error) { return flow.PushRelabelMaxFlowCtx(t.Context(), g, s, d) }),
			func(n *oracle.Network, f []int, value, _ int) error { return checkPreflow(n, f, value) },
		},
		{"MinCostMaxFlowCtx", func(n *oracle.Network) ([]int, int, int, error) {
			g := flow.NewCostNetwork(n.N)
			for _, e := range n.Edges {
				g.AddCostEdge(e.From, e.To, e.Cap, e.Cost)
			}
			value, cost, err := flow.MinCostMaxFlowCtx(t.Context(), g, n.Src, n.Sink)
			return carried(n, g.Network), value, cost, err
		}, oracle.CheckMinCostFlow},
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

// TestFlowCertificates certifies the flow each algorithm leaves in its residual
// network, without comparing it with another algorithm, and proves on every
// answer that the certificate rejects a flow that breaks conservation and a
// value that is off by one.
func TestFlowCertificates(t *testing.T) {
	r := testfw.Begin(t).Rand()
	nets := testfw.AtLeast(r, 150)
	certified, broken := map[string]int{}, map[string]int{}
	for i := range nets {
		n := oracle.RandomNetwork(r, oracle.NetworkSpec{N: 2 + r.IntN(14), MaxCost: 12, NegativeCosts: i%2 == 0, MaxCap: []int{1, 20, 1 << 40}[i%3]})
		if i%3 == 0 {
			n = bipartite(r)
		}
		for _, a := range judgedAlgorithms(t) {
			f, value, cost, err := a.run(n)
			if err != nil {
				t.Fatalf("%s: %v\n%+v", a.name, err, *n)
			}
			if err := a.check(n, f, value, cost); err != nil {
				t.Fatalf("%s: value %d, flow %v: %v\n%+v", a.name, value, f, err, *n)
			}
			certified[a.name]++
			if a.check(n, f, value+1, cost) == nil {
				t.Fatalf("%s: the certificate accepts value %d, the maximum is %d\n%+v", a.name, value+1, value, *n)
			}
			for k, e := range n.Edges {
				// One unit lost on an edge into the sink: neither its tail nor
				// the sink balances any more.
				if f[k] > 0 && e.From != e.To && e.To == n.Sink {
					f[k]--
					broken[a.name]++
					if a.check(n, f, value, cost) == nil {
						t.Fatalf("%s: the certificate accepts flow %v, which loses a unit on edge %d\n%+v", a.name, f, k, *n)
					}
					break
				}
			}
		}
	}
	t.Logf("certified %v, rejected %v broken flows", certified, broken)
	for _, a := range judgedAlgorithms(t) {
		if certified[a.name] != nets || broken[a.name] == 0 {
			t.Errorf("%s: %d of %d networks certified, %d broken flows tried", a.name, certified[a.name], nets, broken[a.name])
		}
	}
}
