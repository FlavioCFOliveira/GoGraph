package oracle_test

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// mutant is a broken algorithm and the judgement that must reject its answer.
type mutant struct {
	name string
	// input draws an input on which the defect shows.
	input func(r *rand.Rand) *oracle.Graph[int64]
	// judge returns the verdict on the correct answer when broken is false and
	// on the defective one when it is true.
	judge func(g *oracle.Graph[int64], broken bool) error
}

func draw(d oracle.Domain, n int) func(r *rand.Rand) *oracle.Graph[int64] {
	return func(r *rand.Rand) *oracle.Graph[int64] { return oracle.Generate[int64](r, d, oracle.Spec{N: n}) }
}

// chain is the path 0→1→…→n−1 with weights 1.
func chain(n int) *oracle.Graph[int64] {
	g := &oracle.Graph[int64]{N: n, Target: graph.NodeID(n - 1)}
	for i := range n - 1 {
		g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: graph.NodeID(i), To: graph.NodeID(i + 1), W: 1})
	}
	return g
}

// skipRelax is a Bellman–Ford that never relaxes arc skip once its target is
// reached: a Dijkstra that loses one relaxation.
func skipRelax(g *oracle.Graph[int64], src graph.NodeID, skip int) *oracle.SSSP[int64] {
	d, _ := oracle.BellmanFord(g.WithoutArc(skip), src)
	return d
}

// parents derives a predecessor array from distances.
func parents(g *oracle.Graph[int64], d *oracle.SSSP[int64]) []graph.NodeID {
	p := make([]graph.NodeID, g.N)
	p[d.Source] = d.Source
	for v, reached := range d.Reached {
		if !reached || graph.NodeID(v) == d.Source {
			continue
		}
		i := slices.IndexFunc(g.Arcs, func(a oracle.Arc[int64]) bool {
			return a.To == graph.NodeID(v) && a.From != a.To && d.Reached[a.From] && d.Dist[a.From]+a.W == d.Dist[v]
		})
		if i >= 0 {
			p[v] = g.Arcs[i].From
		}
	}
	return p
}

// triangle is 0→1 (1), 1→2 (1), 0→2 (5) plus 0→3 (1): the arc 0→2 is beaten by
// the path through 1.
func triangle(*rand.Rand) *oracle.Graph[int64] {
	return &oracle.Graph[int64]{N: 4, Target: 2, Arcs: []oracle.Arc[int64]{
		{From: 0, To: 1, W: 1}, {From: 0, To: 2, W: 5}, {From: 0, To: 3, W: 1}, {From: 1, To: 2, W: 1},
	}}
}

func fixed(g *oracle.Graph[int64]) func(*rand.Rand) *oracle.Graph[int64] {
	return func(*rand.Rand) *oracle.Graph[int64] { return g }
}

func mutants() []mutant {
	return slices.Concat(pathMutants(), scoreMutants(), structureMutants())
}

func pathMutants() []mutant {
	return []mutant{
		{"bfs-depth-plus-one", draw(oracle.DomainCyc, 12), func(g *oracle.Graph[int64], broken bool) error {
			v := oracle.BFS(g, g.Source)
			if broken {
				v[len(v)-1].Depth++
			}
			return oracle.CheckBFS(g, g.Source, v)
		}},
		{"bfs-node-missed", draw(oracle.DomainCyc, 12), func(g *oracle.Graph[int64], broken bool) error {
			v := oracle.BFS(g, g.Source)
			if broken {
				v = v[:len(v)-1]
			}
			return oracle.CheckBFS(g, g.Source, v)
		}},
		{"dfs-is-bfs", fixed(&oracle.Graph[int64]{N: 4, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 0, To: 2}, {From: 1, To: 3}}}),
			func(g *oracle.Graph[int64], broken bool) error {
				v := oracle.DFS(g, 0)
				if broken {
					v = oracle.BFS(g, 0)
				}
				return oracle.CheckDFS(g, 0, v)
			}},
		{"dijkstra-relaxation-skipped", triangle, func(g *oracle.Graph[int64], broken bool) error {
			s, _ := oracle.BellmanFord(g, 0)
			if broken {
				s = skipRelax(g, 0, 3)
			}
			return oracle.CheckSSSP(g, 0, s.Dist, parents(g, s), s.Reached)
		}},
		{"dijkstra-distance-too-small", triangle, func(g *oracle.Graph[int64], broken bool) error {
			s, _ := oracle.BellmanFord(g, 0)
			if broken {
				s.Dist[2]--
			}
			return oracle.CheckSSSP(g, 0, s.Dist, nil, s.Reached)
		}},
		{"parents-form-a-cycle", fixed(&oracle.Graph[int64]{N: 3, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 1, To: 2}, {From: 2, To: 1}}}),
			func(g *oracle.Graph[int64], broken bool) error {
				p := []graph.NodeID{0, 0, 1}
				if broken {
					p[1] = 2 // every arc is tight at weight 0, but 1 and 2 only reach each other
				}
				return oracle.CheckSSSP(g, 0, make([]int64, 3), p, []bool{true, true, true})
			}},
		{"apsp-pivot-skipped", triangle, func(g *oracle.Graph[int64], broken bool) error {
			m, _ := oracle.FloydWarshall(g)
			if broken {
				m, _ = oracle.FloydWarshall(g.WithoutArc(3))
				m.Dist[1*4+2], m.Found[1*4+2] = 1, true
			}
			return oracle.CheckAPSP(g, m.At)
		}},
		{"path-over-a-missing-arc", triangle, func(g *oracle.Graph[int64], broken bool) error {
			if broken {
				return oracle.CheckPath(g, 0, 2, []graph.NodeID{0, 3, 2}, 2)
			}
			return oracle.CheckPath(g, 0, 2, []graph.NodeID{0, 1, 2}, 2)
		}},
		{"kpaths-second-missed", triangle, func(g *oracle.Graph[int64], broken bool) error {
			all, _ := oracle.SimplePaths(g, 0, 2, 100)
			got := slices.Clone(all)
			if broken {
				got[1] = got[0]
			}
			return oracle.CheckKPaths(all, 5, got)
		}},
		{"hop-path-too-long", triangle, func(g *oracle.Graph[int64], broken bool) error {
			if broken {
				return oracle.CheckHopPath(g, 0, 2, []graph.NodeID{0, 1, 2}, 1)
			}
			return oracle.CheckHopPath(g, 0, 2, []graph.NodeID{0, 2}, 1)
		}},
		{"matrix-entry-changed", draw(oracle.DomainCyc, 8), func(g *oracle.Graph[int64], broken bool) error {
			want, _ := oracle.FloydWarshall(g)
			got, _ := oracle.AllPairsBellmanFord(g)
			if broken {
				got.Dist[1]++
			}
			return oracle.SameMatrix(want, got.At)
		}},
		{"arc-weight-changed", draw(oracle.DomainPar, 8), func(g *oracle.Graph[int64], broken bool) error {
			h := g.Clone()
			if broken {
				h.Arcs[0].W++
			}
			return oracle.SameArcs(g, h)
		}},
		{"kpaths-prefix-out-of-order", triangle, func(g *oracle.Graph[int64], broken bool) error {
			all, _ := oracle.SimplePaths(g, 0, 2, 100)
			got := all[:1]
			if broken {
				got = all[1:]
			}
			return oracle.CheckKPathsPrefix(all, got)
		}},
		{"kpaths-truncated", triangle, func(g *oracle.Graph[int64], broken bool) error {
			all, _ := oracle.SimplePaths(g, 0, 2, 100)
			got := slices.Clone(all)
			if broken {
				got = got[:1]
			}
			return oracle.CheckKPaths(all, 5, got)
		}},
		{"topological-order-arc-inverted", draw(oracle.DomainDAG, 12), func(g *oracle.Graph[int64], broken bool) error {
			order := kahn(g)
			if broken {
				a := g.Arcs[0]
				i, j := slices.Index(order, a.From), slices.Index(order, a.To)
				order[i], order[j] = order[j], order[i]
			}
			return oracle.CheckTopologicalOrder(g, order)
		}},
		{"scc-two-merged", fixed(chain(3)), func(g *oracle.Graph[int64], broken bool) error {
			c := oracle.SCC(g)
			if broken {
				c = [][]graph.NodeID{{0, 1}, {2}}
			}
			return oracle.CheckSCC(g, c)
		}},
		{"scc-one-split", draw(oracle.DomainCyc, 8), func(g *oracle.Graph[int64], broken bool) error {
			c := oracle.SCC(g)
			if broken {
				c = [][]graph.NodeID{c[0][:4], c[0][4:]}
			}
			return oracle.CheckSCC(g, c)
		}},
		{"wcc-components-merged", draw(oracle.DomainDisc, 12), func(g *oracle.Graph[int64], broken bool) error {
			l, k := oracle.WCC(g)
			if broken {
				for v := range l {
					if l[v] == k-1 {
						l[v] = 0
					}
				}
				k--
			}
			return oracle.CheckWCC(g, l, k)
		}},
		{"wcc-ghost-labelled", draw(oracle.DomainGhost, 12), func(g *oracle.Graph[int64], broken bool) error {
			l, k := oracle.WCC(g)
			if broken {
				l[g.N-1] = 0
			}
			return oracle.CheckWCC(g, l, k)
		}},
		{"closure-not-reflexive", draw(oracle.DomainGhost, 8), func(g *oracle.Graph[int64], broken bool) error {
			hops := oracle.AllHops(g)
			return oracle.CheckClosure(g, func(u, v graph.NodeID) bool {
				in := int(u) < g.N && int(v) < g.N
				return in && hops[u][v] >= 0 && (!broken || u != v || !g.Ghost[u])
			})
		}},
		{"diameter-off-by-one", draw(oracle.DomainCyc, 10), func(g *oracle.Graph[int64], broken bool) error {
			lo := oracle.Diameter(g)
			if broken {
				lo--
			}
			return oracle.CheckDiameterBounds(lo, lo, true, oracle.Diameter(g))
		}},
	}
}

func scoreMutants() []mutant {
	const d = 0.85
	return []mutant{
		{"betweenness-parallel-arcs-ignored", fixed(&oracle.Graph[int64]{N: 4, Arcs: []oracle.Arc[int64]{
			{From: 0, To: 1}, {From: 0, To: 1}, {From: 0, To: 2}, {From: 1, To: 3}, {From: 2, To: 3},
		}}), func(g *oracle.Graph[int64], broken bool) error {
			b := rats(oracle.Betweenness(g))
			if broken {
				b = rats(oracle.Betweenness(g.Simple(false)))
			}
			return oracle.WithinRat(oracle.Betweenness(g), b, 1e-12)
		}},
		{"betweenness-endpoints-counted", fixed(chain(4)), func(g *oracle.Graph[int64], broken bool) error {
			b := rats(oracle.Betweenness(g))
			if broken {
				b[0]++
			}
			return oracle.CheckBetweenness(g, b)
		}},
		{"pagerank-no-dangling-redistribution", draw(oracle.DomainDAG, 12), func(g *oracle.Graph[int64], broken bool) error {
			x, err := oracle.PageRank(g, d)
			if err != nil {
				return err
			}
			if broken {
				x = pageRankWithoutDangling(g, d)
			}
			return oracle.CheckPageRank(g, d, 1e-10, x)
		}},
		{"pagerank-stopped-early", draw(oracle.DomainSparse, 12), func(g *oracle.Graph[int64], broken bool) error {
			x, err := oracle.PageRank(g, d)
			if err != nil {
				return err
			}
			if broken {
				i := slices.Index(g.Live(), true)
				j := i + 1 + slices.Index(g.Live()[i+1:], true)
				x[i], x[j] = x[i]+1e-6, x[j]-1e-6
			}
			return oracle.CheckPageRank(g, d, 1e-10, x)
		}},
		{"ppr-dangling-mass-lost", fixed(chain(4)), func(g *oracle.Graph[int64], broken bool) error {
			exact, err := oracle.PersonalisedPageRank(g, d, 0)
			if err != nil {
				return err
			}
			p := slices.Clone(exact)
			if broken {
				for i, w := 0, 1-d; i < 4; i, w = i+1, w*d { // one pass, nothing returns to the source
					p[i] = w
				}
			}
			return oracle.CheckPush(g, 0, 1e-6, p, exact)
		}},
		{"katz-out-arcs", draw(oracle.DomainDAG, 10), func(g *oracle.Graph[int64], broken bool) error {
			h := g
			if broken {
				h = g.Reverse()
			}
			x, err := oracle.Katz(h, 0.1, 1)
			if err != nil {
				return err
			}
			return oracle.CheckKatz(g, 0.1, 1e-9, x)
		}},
		{"eigenvector-uniform", draw(oracle.DomainSparse, 10), func(g *oracle.Graph[int64], broken bool) error {
			x := oracle.PowerEigenvector(g.Symmetric(), 20_000)
			if broken {
				x = oracle.PowerEigenvector(g.Symmetric(), 0)
			}
			return oracle.CheckEigenvector(g.Symmetric(), 1e-6, x)
		}},
	}
}

func structureMutants() []mutant {
	return []mutant{
		{"coreness-too-large", draw(oracle.DomainTies, 6), func(g *oracle.Graph[int64], broken bool) error {
			c := oracle.Coreness(g)
			if broken {
				c[0]++
			}
			return oracle.CheckCoreness(g, c)
		}},
		{"coreness-too-small", draw(oracle.DomainTies, 6), func(g *oracle.Graph[int64], broken bool) error {
			c := oracle.Coreness(g)
			if broken {
				for i := range c {
					c[i]--
				}
			}
			return oracle.CheckCoreness(g, c)
		}},
		{"triangles-counted-twice", draw(oracle.DomainTies, 5), func(g *oracle.Graph[int64], broken bool) error {
			total, per := oracle.Triangles(g)
			if broken {
				total *= 2
			}
			return oracle.CheckTriangles(g, total, per)
		}},
		{"parallel-edge-is-a-bridge", fixed(&oracle.Graph[int64]{N: 3, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 1, To: 0}, {From: 1, To: 2}}}),
			func(g *oracle.Graph[int64], broken bool) error {
				b := oracle.Bridges(g)
				if broken {
					b = append(b, [2]graph.NodeID{0, 1})
				}
				return oracle.CheckBlocks(g, oracle.Blocks(g), b, oracle.ArticulationPoints(g))
			}},
		{"blocks-merged-at-a-cut", fixed(chain(3)), func(g *oracle.Graph[int64], broken bool) error {
			if broken {
				return oracle.CheckBlocks(g, [][]graph.NodeID{{0, 1, 2}}, nil, nil)
			}
			return oracle.CheckBlocks(g, oracle.Blocks(g), oracle.Bridges(g), oracle.ArticulationPoints(g))
		}},
		{"cycle-split-into-blocks", fixed(chain(3).WithArcs(oracle.Arc[int64]{From: 2, To: 0})), func(g *oracle.Graph[int64], broken bool) error {
			if broken {
				all := [][2]graph.NodeID{{0, 1}, {1, 2}, {0, 2}}
				return oracle.CheckBlocks(g, [][]graph.NodeID{{0, 1}, {1, 2}, {0, 2}}, all, []graph.NodeID{0, 1, 2})
			}
			return oracle.CheckBlocks(g, oracle.Blocks(g), oracle.Bridges(g), oracle.ArticulationPoints(g))
		}},
		{"spanning-tree-not-minimum", triangle, func(g *oracle.Graph[int64], broken bool) error {
			tree := []oracle.Arc[int64]{g.Arcs[0], g.Arcs[2], g.Arcs[3]}
			total := int64(3)
			if broken {
				tree[2], total = g.Arcs[1], 7
			}
			return oracle.CheckForest(g, tree, total)
		}},
		{"prim-parent-not-minimum", triangle, func(g *oracle.Graph[int64], broken bool) error {
			parent, total := []graph.NodeID{0, 0, 1, 0}, int64(3)
			if broken {
				parent[2], total = 0, 7
			}
			return oracle.CheckTree(g, 0, parent, []bool{true, true, true, true}, total)
		}},
		{"euler-arc-used-twice", fixed(&oracle.Graph[int64]{N: 2, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 1, To: 0}, {From: 0, To: 0}}}),
			func(g *oracle.Graph[int64], broken bool) error {
				trail := []graph.NodeID{0, 0, 1, 0}
				if broken {
					trail = []graph.NodeID{0, 0, 0, 1}
				}
				return oracle.CheckTrail(g, trail, false)
			}},
		{"matching-invalid-pair", fixed(bipartitePath()), func(g *oracle.Graph[int64], broken bool) error {
			l, r := []graph.NodeID{3, 2}, []graph.NodeID{oracle.Unmatched, oracle.Unmatched, 1, 0}
			if broken {
				l, r = []graph.NodeID{2, 3}, []graph.NodeID{oracle.Unmatched, oracle.Unmatched, 0, 1} // 1–3 is no arc
			}
			return oracle.CheckMatching(g, 2, l, r, 2)
		}},
		{"matching-not-maximum", fixed(bipartitePath()), func(g *oracle.Graph[int64], broken bool) error {
			l, r, size := []graph.NodeID{3, 2}, []graph.NodeID{oracle.Unmatched, oracle.Unmatched, 1, 0}, 2
			if broken { // 0–2 alone blocks 1; the augmenting path 1–2–0–3 remains
				l, r, size = []graph.NodeID{2, oracle.Unmatched}, []graph.NodeID{oracle.Unmatched, oracle.Unmatched, 0, oracle.Unmatched}, 1
			}
			return oracle.CheckMatching(g, 2, l, r, size)
		}},
		{"assignment-greedy", fixed(nil), func(_ *oracle.Graph[int64], broken bool) error {
			m := &oracle.CostMatrix{N: 2, M: 3, Cost: []float64{1, 2, 9, 1, 8, 9}}
			if broken { // the greedy row-by-row choice
				return oracle.CheckAssignment(m, []int{0, 1}, 9)
			}
			return oracle.CheckAssignment(m, []int{1, 0}, 3)
		}},
		{"assignment-free-column-ignored", fixed(nil), func(_ *oracle.Graph[int64], broken bool) error {
			m := &oracle.CostMatrix{N: 1, M: 2, Cost: []float64{5, 3}}
			if broken {
				return oracle.CheckAssignment(m, []int{0}, 5)
			}
			return oracle.CheckAssignment(m, []int{1}, 3)
		}},
		{"flow-conservation-violated", fixed(nil), func(_ *oracle.Graph[int64], broken bool) error {
			n := diamond()
			value, f := oracle.MaxFlow(n)
			if broken {
				f[2]--
			}
			return oracle.CheckFlow(n, f, value)
		}},
		{"flow-not-maximum", fixed(nil), func(_ *oracle.Graph[int64], broken bool) error {
			n := diamond()
			value, f := oracle.MaxFlow(n)
			if broken {
				value, f = 0, make([]int, len(n.Edges))
			}
			return oracle.CheckFlow(n, f, value)
		}},
		{"flow-not-cheapest", fixed(nil), func(_ *oracle.Graph[int64], broken bool) error {
			n := &oracle.Network{N: 3, Src: 0, Sink: 2, Edges: []oracle.FlowEdge{
				{From: 0, To: 1, Cap: 1, Cost: 1}, {From: 1, To: 2, Cap: 1, Cost: 1}, {From: 1, To: 2, Cap: 1, Cost: 5},
			}}
			if broken {
				return oracle.CheckMinCostFlow(n, []int{1, 0, 1}, 1, 6)
			}
			return oracle.CheckMinCostFlow(n, []int{1, 1, 0}, 1, 2)
		}},
		{"global-cut-weight-wrong", fixed(chain(3)), func(g *oracle.Graph[int64], broken bool) error {
			weight := 1
			if broken {
				weight = 2
			}
			return oracle.CheckGlobalCut(oracle.WeightMatrix(g), 3, []int{0}, []int{1, 2}, weight)
		}},
		{"community-disconnected", fixed(chain(3)), func(g *oracle.Graph[int64], broken bool) error {
			labels := []int{0, 0, 1}
			if broken {
				labels = []int{0, 1, 0}
			}
			return oracle.CheckPartition(g, labels, 2, true, true)
		}},
		{"raw-label-of-another-component", draw(oracle.DomainDisc, 10), func(g *oracle.Graph[int64], broken bool) error {
			labels := oracle.CDLP(g, 3)
			if broken {
				labels[g.Source] = int(g.Target)
			}
			return oracle.CheckRawLabels(g, labels)
		}},
		{"bridge-missed", fixed(chain(4)), func(g *oracle.Graph[int64], broken bool) error {
			b := [][2]graph.NodeID{{2, 1}, {0, 1}, {2, 3}}
			if broken {
				b = b[1:]
			}
			return oracle.SameBridges(oracle.Bridges(g), b)
		}},
		{"rak-minority-label", draw(oracle.DomainTies, 5), func(g *oracle.Graph[int64], broken bool) error {
			labels := make([]int, g.N)
			if broken {
				labels[1] = 1
			}
			return oracle.CheckRAK(g, labels)
		}},
	}
}

// diamond is a network of maximum flow 5 over two disjoint routes.
func diamond() *oracle.Network {
	return &oracle.Network{N: 4, Src: 0, Sink: 3, Edges: []oracle.FlowEdge{
		{From: 0, To: 1, Cap: 3}, {From: 0, To: 2, Cap: 2}, {From: 1, To: 3, Cap: 4}, {From: 2, To: 3, Cap: 2},
	}}
}

// bipartitePath joins left {0, 1} to right {2, 3}: 0–2, 0–3, 1–2.
func bipartitePath() *oracle.Graph[int64] {
	return &oracle.Graph[int64]{N: 4, NLeft: 2, Arcs: []oracle.Arc[int64]{{From: 0, To: 2}, {From: 0, To: 3}, {From: 1, To: 2}}}
}

// kahn returns a topological order of an acyclic graph's live ids.
func kahn(g *oracle.Graph[int64]) []graph.NodeID {
	left, live := g, g.Live()
	var order []graph.NodeID
	for len(order) < g.LiveCount() {
		in := left.In()
		v := 0
		for !live[v] || len(in[v]) > 0 {
			v++
		}
		live[v] = false
		order = append(order, graph.NodeID(v))
		left = left.Clone()
		left.Arcs = slices.DeleteFunc(left.Arcs, func(a oracle.Arc[int64]) bool { return a.From == graph.NodeID(v) })
	}
	return order
}

// pageRankWithoutDangling is a power iteration that drops the mass of ids
// without out-arcs and rescales the result to sum 1.
func pageRankWithoutDangling(g *oracle.Graph[int64], d float64) []float64 {
	x, live, out := make([]float64, g.N), g.Live(), g.Out()
	for range 200 {
		next := make([]float64, g.N)
		var sum float64
		for v := range next {
			if live[v] {
				next[v] += (1 - d) / float64(g.LiveCount())
			}
			for _, k := range out[v] {
				next[g.Arcs[k].To] += d * x[v] / float64(len(out[v]))
			}
		}
		for _, v := range next {
			sum += v
		}
		for v := range next {
			next[v] /= sum
		}
		x = next
	}
	return x
}

// TestMutantsRejected feeds every reference and certificate the correct answer,
// which it must accept, and a defective one, which it must reject.
func TestMutantsRejected(t *testing.T) {
	env := testfw.Begin(t)
	for _, m := range mutants() {
		t.Run(m.name, func(t *testing.T) {
			r := env.Fork()
			for range testfw.AtLeast(r, 5) {
				g := m.input(r)
				if err := m.judge(g, false); err != nil {
					t.Fatalf("the correct answer is rejected: %v\n%v", err, g)
				}
				if err := m.judge(g, true); err == nil {
					t.Fatalf("the mutant survives\n%v", g)
				}
			}
		})
	}
}
