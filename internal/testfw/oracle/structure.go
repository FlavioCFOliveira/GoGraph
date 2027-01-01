package oracle

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// The functions of this file read the arc list in the edge view: one arc is one
// undirected edge.

// Coreness returns the coreness of every id by its definition: for k = 1, 2, …
// delete vertices of remaining degree below k until none is left; the coreness
// of v is the largest k it survives. The degree counts parallel edges by
// multiplicity and a self-loop once, as the arcs of g.Symmetric() do.
func Coreness[W Weight](g *Graph[W]) []int {
	core := make([]int, g.N)
	alive := make([]bool, g.N)
	for i := range alive {
		alive[i] = true
	}
	for k := 1; ; k++ {
		if peel(g, alive, k) == 0 {
			return core
		}
		for v, a := range alive {
			if a {
				core[v] = k
			}
		}
	}
}

// peel deletes from alive every vertex whose degree among the alive vertices is
// below k, until none is left, and returns the number of survivors.
func peel[W Weight](g *Graph[W], alive []bool, k int) int {
	for {
		deg := aliveDegrees(g, alive)
		removed, left := false, 0
		for v := range alive {
			switch {
			case !alive[v]:
			case deg[v] < k:
				alive[v], removed = false, true
			default:
				left++
			}
		}
		if !removed {
			return left
		}
	}
}

func aliveDegrees[W Weight](g *Graph[W], alive []bool) []int {
	deg := make([]int, g.N)
	for _, a := range g.Arcs {
		if alive[a.From] && alive[a.To] {
			deg[a.From]++
			if a.From != a.To {
				deg[a.To]++
			}
		}
	}
	return deg
}

// CheckCoreness verifies a coreness vector: for every k, the set
// H_k = {v : core(v) ≥ k} has minimum degree at least k inside itself (so no
// value is too large), and peeling H_k at k+1 removes every v with core(v) = k
// (so none is too small).
func CheckCoreness[W Weight](g *Graph[W], core []int) error {
	if len(core) != g.N {
		return fmt.Errorf("%d values for %d ids", len(core), g.N)
	}
	for k := 0; k <= slices.Max(append(slices.Clone(core), 0)); k++ {
		alive := make([]bool, g.N)
		for v := range alive {
			alive[v] = core[v] >= k
		}
		for v, d := range aliveDegrees(g, alive) {
			if alive[v] && d < k {
				return fmt.Errorf("id %d has coreness %d but degree %d in the %d-core", v, core[v], d, k)
			}
		}
		peel(g, alive, k+1)
		for v := range alive {
			if alive[v] && core[v] == k {
				return fmt.Errorf("id %d has coreness %d but survives in the %d-core", v, k, k+1)
			}
		}
	}
	for v, c := range core {
		if c < 0 {
			return fmt.Errorf("id %d has coreness %d", v, c)
		}
	}
	return nil
}

// Triangles returns the number of triangles through each id and in total, by
// enumerating i < j < k over the adjacency matrix. Parallel edges count once and
// self-loops not at all; compare with production on [Graph.Simple] graphs only.
func Triangles[W Weight](g *Graph[W]) (total int64, perNode []int64) {
	adj := make([][]bool, g.N)
	for i := range adj {
		adj[i] = make([]bool, g.N)
	}
	for _, a := range g.Arcs {
		adj[a.From][a.To], adj[a.To][a.From] = true, true
	}
	perNode = make([]int64, g.N)
	for i := range g.N {
		for j := i + 1; j < g.N; j++ {
			for k := j + 1; k < g.N && adj[i][j]; k++ {
				if adj[i][k] && adj[j][k] {
					total++
					perNode[i]++
					perNode[j]++
					perNode[k]++
				}
			}
		}
	}
	return total, perNode
}

// CheckTriangles verifies the counting identities of a triangle count on a
// simple graph: total = Σ perNode / 3, and perNode(v) ≤ C(deg(v), 2) without
// being negative.
func CheckTriangles[W Weight](g *Graph[W], total int64, perNode []int64) error {
	if len(perNode) != g.N {
		return fmt.Errorf("%d counts for %d ids", len(perNode), g.N)
	}
	near := make([]map[graph.NodeID]bool, g.N)
	for i := range near {
		near[i] = map[graph.NodeID]bool{}
	}
	for _, a := range g.Arcs {
		if a.From != a.To {
			near[a.From][a.To], near[a.To][a.From] = true, true
		}
	}
	var sum int64
	for v, c := range perNode {
		d := int64(len(near[v]))
		if c < 0 || c > d*(d-1)/2 {
			return fmt.Errorf("id %d of degree %d is in %d triangles", v, d, c)
		}
		sum += c
	}
	if sum != 3*total {
		return fmt.Errorf("the counts sum to %d, want 3·%d", sum, total)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Articulation points, bridges and blocks.

// components returns the number of components of the vertices that have a
// non-loop edge, over the edges keep admits, and ignoring vertex without.
func (g *Graph[W]) components(without int, keep func(edge int) bool) int {
	uf := newUnionFind(g.N)
	in := make([]bool, g.N)
	merged := 0
	for i, a := range g.Arcs {
		if a.From == a.To {
			continue
		}
		in[a.From], in[a.To] = true, true
		if a.From != nid(without) && a.To != nid(without) && keep(i) && uf.union(a.From, a.To) {
			merged++
		}
	}
	n := 0
	for v, i := range in {
		if i && v != without {
			n++
		}
	}
	return n - merged
}

// ArticulationPoints returns, ascending, the vertices whose removal increases
// the number of connected components, by removing each in turn (Diestel, Graph
// Theory, 5th ed., §1.4).
func ArticulationPoints[W Weight](g *Graph[W]) []graph.NodeID {
	every := func(int) bool { return true }
	base := g.components(g.N, every)
	var out []graph.NodeID
	for v := range g.N {
		// Removing a leaf leaves the count; removing an isolated K2 end
		// leaves its partner as a component.
		if g.components(v, every) > base {
			out = append(out, nid(v))
		}
	}
	return out
}

// Bridges returns the edges whose removal increases the number of connected
// components, as (smaller id, larger id) in ascending order, by removing each
// edge in turn. An edge with a parallel copy is never a bridge.
func Bridges[W Weight](g *Graph[W]) [][2]graph.NodeID {
	base := g.components(g.N, func(int) bool { return true })
	var out [][2]graph.NodeID
	for i, a := range g.Arcs {
		if a.From != a.To && g.components(g.N, func(e int) bool { return e != i }) > base {
			out = append(out, [2]graph.NodeID{min(a.From, a.To), max(a.From, a.To)})
		}
	}
	slices.SortFunc(out, comparePairs)
	return out
}

func comparePairs(a, b [2]graph.NodeID) int {
	return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
}

// Blocks returns the vertex sets of the biconnected components: two non-loop
// edges belong to one block iff they lie on a common cycle, which holds iff two
// vertex-disjoint paths join their endpoint pairs (Menger, Fund. Math. 10, 1927;
// Diestel §3.1, §3.3), decided by augmenting a unit-capacity vertex-split flow.
// It shares nothing with depth-first low-points. O(E²·(N+E)): keep N ≤ 12.
func Blocks[W Weight](g *Graph[W]) [][]graph.NodeID {
	var edges []int
	for i, a := range g.Arcs {
		if a.From != a.To {
			edges = append(edges, i)
		}
	}
	var classes [][]int
next:
	for _, e := range edges {
		for c, class := range classes {
			if twoDisjointPaths(g, g.Arcs[e], g.Arcs[class[0]]) {
				classes[c] = append(classes[c], e)
				continue next
			}
		}
		classes = append(classes, []int{e})
	}
	out := make([][]graph.NodeID, len(classes))
	for c, class := range classes {
		for _, e := range class {
			out[c] = append(out[c], g.Arcs[e].From, g.Arcs[e].To)
		}
		slices.Sort(out[c])
		out[c] = slices.Compact(out[c])
	}
	return sortedClasses(out)
}

// twoDisjointPaths reports whether two vertex-disjoint paths (possibly of
// length 0) join {e.From, e.To} to {f.From, f.To}.
func twoDisjointPaths[W Weight](g *Graph[W], e, f Arc[W]) bool {
	// Vertex v is split into in-node 2v and out-node 2v+1 joined by one unit.
	n := &Network{N: 2*g.N + 2, Src: 2 * g.N, Sink: 2*g.N + 1}
	link := func(u, v int) { n.Edges = append(n.Edges, FlowEdge{From: u, To: v, Cap: 1}) }
	for v := range g.N {
		link(2*v, 2*v+1)
	}
	for _, a := range g.Arcs {
		u, v := int(a.From), int(a.To) //nolint:gosec // vertex ids below N
		if u != v {
			link(2*u+1, 2*v)
			link(2*v+1, 2*u)
		}
	}
	for _, v := range []graph.NodeID{e.From, e.To} {
		link(n.Src, 2*int(v)) //nolint:gosec // vertex id below N
	}
	for _, v := range []graph.NodeID{f.From, f.To} {
		link(2*int(v)+1, n.Sink) //nolint:gosec // vertex id below N
	}
	value, _ := MaxFlow(n)
	return value == 2
}

// CheckBlocks verifies biconnected components, bridges and articulation points
// against each other and the graph: both ends of every non-loop edge lie
// together in exactly one block; every block is one edge (parallel copies
// allowed) or connected without a cut vertex; two blocks share at most one
// vertex; the articulation points are the vertices of two or more blocks; the
// bridges are the two-vertex blocks of one edge; and the block graph of each
// component is a tree: #blocks + #cuts = Σ_{cut v} b(v) + #components (Diestel
// §3.1). A block that should be merged with another breaks the tree identity or
// the shared-vertex rule.
func CheckBlocks[W Weight](g *Graph[W], blocks [][]graph.NodeID, bridges [][2]graph.NodeID, cuts []graph.NodeID) error {
	in := make([]map[graph.NodeID]bool, len(blocks))
	count := make([]int, g.N)
	for b, block := range blocks {
		in[b] = map[graph.NodeID]bool{}
		for _, v := range block {
			if v >= nid(g.N) || in[b][v] {
				return fmt.Errorf("block %d %v: id %d is out of range or repeated", b, block, v)
			}
			in[b][v] = true
			count[v]++
		}
		for a := range b {
			shared := 0
			for _, v := range block {
				if in[a][v] {
					shared++
				}
			}
			if shared > 1 {
				return fmt.Errorf("blocks %v and %v share %d vertices", blocks[a], block, shared)
			}
		}
	}
	inner := make([]*Graph[W], len(blocks))
	for b := range blocks {
		inner[b] = &Graph[W]{N: g.N}
	}
	for _, a := range g.Arcs {
		home := -1
		for b := range blocks {
			if a.From != a.To && in[b][a.From] && in[b][a.To] {
				home = b // unique: two blocks share at most one vertex
			}
		}
		if a.From == a.To {
			continue
		}
		if home < 0 {
			return fmt.Errorf("edge %d–%d is in no block", a.From, a.To)
		}
		inner[home].Arcs = append(inner[home].Arcs, a)
	}
	every := func(int) bool { return true }
	var wantBridges [][2]graph.NodeID
	for b, h := range inner {
		if h.LiveCount() != len(blocks[b]) || h.components(g.N, every) != 1 || len(ArticulationPoints(h)) > 0 {
			return fmt.Errorf("block %v is not biconnected", blocks[b])
		}
		if len(h.Arcs) == 1 {
			a := h.Arcs[0]
			wantBridges = append(wantBridges, [2]graph.NodeID{min(a.From, a.To), max(a.From, a.To)})
		}
	}
	var wantCuts []graph.NodeID
	memberships := 0
	for v, c := range count {
		if c > 1 {
			wantCuts = append(wantCuts, nid(v))
			memberships += c
		}
	}
	if comps := g.components(g.N, every); len(blocks)+len(wantCuts) != memberships+comps {
		return fmt.Errorf("the block graph is not a forest: %d blocks, %d cut vertices, %d memberships, %d components",
			len(blocks), len(wantCuts), memberships, comps)
	}
	gotCuts := slices.Clone(cuts)
	slices.Sort(gotCuts)
	if !slices.Equal(gotCuts, wantCuts) {
		return fmt.Errorf("articulation points %v, the blocks imply %v", gotCuts, wantCuts)
	}
	return SameBridges(wantBridges, bridges)
}

// SameBridges returns an error unless a and b hold the same undirected edges, in
// any order and orientation.
func SameBridges(a, b [][2]graph.NodeID) error {
	norm := func(in [][2]graph.NodeID) [][2]graph.NodeID {
		out := make([][2]graph.NodeID, 0, len(in))
		for _, e := range in {
			out = append(out, [2]graph.NodeID{min(e[0], e[1]), max(e[0], e[1])})
		}
		slices.SortFunc(out, comparePairs)
		return out
	}
	if x, y := norm(a), norm(b); !slices.Equal(x, y) {
		return fmt.Errorf("bridges %v and %v", x, y)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Minimum spanning forests.

// Forest is the value of a minimum spanning forest. The edge set is not unique
// under ties; the total and the number of edges are.
type Forest[W Weight] struct {
	Total W
	Edges int
	// TreeTotal[v] is the total weight of the tree of v's component: what
	// Prim's algorithm rooted at v returns; 0 for an id without an arc.
	TreeTotal []W
}

// MinimumForest returns the minimum spanning forest value by Kruskal's greedy
// rule over the sorted edge list (CLRS 3e §23.2). [BruteForest] is the
// independent exhaustive form.
func MinimumForest[W Weight](g *Graph[W]) Forest[W] {
	arcs := slices.Clone(g.Arcs)
	slices.SortStableFunc(arcs, func(a, b Arc[W]) int { return cmp.Compare(a.W, b.W) })
	uf := newUnionFind(g.N)
	var tree []Arc[W]
	for _, a := range arcs {
		if uf.union(a.From, a.To) {
			tree = append(tree, a)
		}
	}
	return forestValue(g.N, uf, tree)
}

func forestValue[W Weight](n int, uf *unionFind, tree []Arc[W]) Forest[W] {
	f := Forest[W]{Edges: len(tree), TreeTotal: make([]W, n)}
	byRoot := make([]W, n)
	for _, a := range tree {
		f.Total += a.W
		byRoot[uf.find(int(a.From))] += a.W //nolint:gosec // vertex id below n
	}
	for v := range n {
		f.TreeTotal[v] = byRoot[uf.find(v)]
	}
	return f
}

// BruteForest returns the minimum spanning forest value by trying every set of
// live − components edges, at most 2^24 sets: it panics above 24 edges.
func BruteForest[W Weight](g *Graph[W]) Forest[W] {
	if len(g.Arcs) > 24 {
		panic(fmt.Sprintf("oracle: BruteForest: %d edges, at most 24", len(g.Arcs)))
	}
	_, k := WCC(g)
	need := g.LiveCount() - k
	var best Forest[W]
	found := false
	for set := range uint(1) << len(g.Arcs) {
		if bits.OnesCount(set) != need {
			continue
		}
		uf := newUnionFind(g.N)
		tree := make([]Arc[W], 0, need)
		for i, a := range g.Arcs {
			if set>>i&1 == 1 && uf.union(a.From, a.To) {
				tree = append(tree, a)
			}
		}
		if len(tree) != need {
			continue
		}
		if f := forestValue(g.N, uf, tree); !found || f.Total < best.Total {
			best, found = f, true
		}
	}
	return best
}

// CheckForest verifies a minimum spanning forest given by its edges: each is an
// edge of g of that weight, used once; they form a forest of live − components
// edges; their weights sum to total; and for every edge of g the largest weight
// on the tree path between its ends is at most its weight, the cycle optimality
// condition (Ahuja, Magnanti and Orlin, Network Flows, 1993, §13.3; CLRS 3e Thm
// 23.1).
func CheckForest[W Weight](g *Graph[W], tree []Arc[W], total W) error {
	_, k := WCC(g)
	if want := g.LiveCount() - k; len(tree) != want {
		return fmt.Errorf("%d edges, want %d live ids − %d components", len(tree), g.LiveCount(), k)
	}
	return checkOptimalTree(g, tree, total, func(graph.NodeID) bool { return true })
}

// CheckTree verifies the result of Prim's algorithm rooted at src: found is the
// component of src; parent[src] = src; the parent edges, each at the minimum
// weight of its parallel copies, form a spanning tree of that component with sum
// total and satisfy the cycle optimality of [CheckForest].
func CheckTree[W Weight](g *Graph[W], src graph.NodeID, parent []graph.NodeID, found []bool, total W) error {
	if len(parent) != g.N || len(found) != g.N {
		return fmt.Errorf("arrays of %d and %d entries for %d ids", len(parent), len(found), g.N)
	}
	s := g.Symmetric()
	var tree []Arc[W]
	for v, d := range Hops(s, src) {
		if found[v] != (d >= 0) {
			return fmt.Errorf("id %d: found %t, in the component of %d %t", v, found[v], src, d >= 0)
		}
		if d < 0 {
			continue
		}
		p := parent[v]
		if nid(v) == src {
			if p != src {
				return fmt.Errorf("parent[source %d] = %d", src, p)
			}
			continue
		}
		w, ok := s.minArc(p, nid(v))
		if !ok || p == nid(v) {
			return fmt.Errorf("id %d: no edge to its parent %d", v, p)
		}
		tree = append(tree, Arc[W]{From: p, To: nid(v), W: w})
	}
	return checkOptimalTree(g, tree, total, func(v graph.NodeID) bool { return found[v] })
}

// checkOptimalTree verifies that tree is a minimum spanning forest of the
// vertices for which in holds.
func checkOptimalTree[W Weight](g *Graph[W], tree []Arc[W], total W, in func(graph.NodeID) bool) error {
	uf := newUnionFind(g.N)
	left := slices.Clone(g.Arcs)
	var sum W
	for _, t := range tree {
		i := slices.IndexFunc(left, func(a Arc[W]) bool {
			return a.W == t.W && ((a.From == t.From && a.To == t.To) || (a.From == t.To && a.To == t.From))
		})
		if i < 0 {
			return fmt.Errorf("edge %d–%d of weight %v does not exist or is used twice", t.From, t.To, t.W)
		}
		left = slices.Delete(left, i, i+1)
		if !uf.union(t.From, t.To) {
			return fmt.Errorf("edge %d–%d closes a cycle", t.From, t.To)
		}
		sum += t.W
	}
	if sum != total {
		return fmt.Errorf("the edges weigh %v, reported %v", sum, total)
	}
	forest := &Graph[W]{N: g.N, Arcs: tree}
	inc := forest.edges()
	for _, a := range g.Arcs {
		if a.From == a.To || !in(a.From) {
			continue
		}
		heaviest, ok := treePathMax(forest, inc, a.From, a.To)
		if !ok {
			return fmt.Errorf("edge %d–%d joins two trees", a.From, a.To)
		}
		if heaviest > a.W {
			return fmt.Errorf("edge %d–%d of weight %v is lighter than %v on the tree path between its ends",
				a.From, a.To, a.W, heaviest)
		}
	}
	return nil
}

// treePathMax returns the largest weight on the path from u to v in a forest.
func treePathMax[W Weight](forest *Graph[W], inc [][]int, u, v graph.NodeID) (W, bool) {
	var walk func(x graph.NodeID, via int) (W, bool)
	walk = func(x graph.NodeID, via int) (W, bool) {
		for _, k := range inc[x] {
			if k == via {
				continue
			}
			a := forest.Arcs[k]
			y := a.other(x)
			if y == v {
				return a.W, true
			}
			if w, ok := walk(y, k); ok {
				return max(w, a.W), true
			}
		}
		return 0, false
	}
	return walk(u, -1)
}

// ---------------------------------------------------------------------------
// Euler trails.

// EulerVerdict says whether a graph has a trail that uses every arc once.
type EulerVerdict struct {
	// Trail reports that one exists; Circuit that it is closed.
	Trail, Circuit bool
	// Start is, for a directed open trail, the vertex it must start at.
	Start graph.NodeID
}

// DirectedEuler decides Euler's conditions for the directed reading: the
// vertices with an arc lie in one weak component, and either every vertex has
// equal in- and out-degree, or exactly one has one more out-arc (the start) and
// one has one more in-arc (Diestel §1.8). A graph without arcs has no trail:
// search.ErrNoEulerian.
func DirectedEuler[W Weight](g *Graph[W]) EulerVerdict {
	if _, k := WCC(g); k != 1 {
		return EulerVerdict{}
	}
	in, out := g.In(), g.Out()
	starts, ends, other := 0, 0, 0
	var start graph.NodeID
	for v := range g.N {
		switch len(out[v]) - len(in[v]) {
		case 0:
		case 1:
			starts++
			start = nid(v)
		case -1:
			ends++
		default:
			other++
		}
	}
	switch {
	case other == 0 && starts == 0 && ends == 0:
		return EulerVerdict{Trail: true, Circuit: true}
	case other == 0 && starts == 1 && ends == 1:
		return EulerVerdict{Trail: true, Start: start}
	}
	return EulerVerdict{}
}

// UndirectedEuler decides Euler's conditions in the edge view: the vertices with
// an edge lie in one component and zero or two of them have odd degree, a
// self-loop adding 2 (Diestel §1.8).
func UndirectedEuler[W Weight](g *Graph[W]) EulerVerdict {
	if _, k := WCC(g); k != 1 {
		return EulerVerdict{}
	}
	deg := make([]int, g.N)
	for _, a := range g.Arcs {
		deg[a.From]++
		deg[a.To]++
	}
	odd := 0
	for _, d := range deg {
		odd += d % 2
	}
	return EulerVerdict{Trail: odd == 0 || odd == 2, Circuit: odd == 0}
}

// CheckTrail verifies an Euler trail: arcs+1 vertices, each consecutive pair
// joined by an arc (in its direction unless undirected is set), every arc of the
// multigraph used exactly once.
func CheckTrail[W Weight](g *Graph[W], trail []graph.NodeID, undirected bool) error {
	if len(trail) != len(g.Arcs)+1 || len(g.Arcs) == 0 {
		return fmt.Errorf("a trail of %d vertices for %d arcs", len(trail), len(g.Arcs))
	}
	left := map[[2]graph.NodeID]int{}
	key := func(u, v graph.NodeID) [2]graph.NodeID {
		if undirected && v < u {
			u, v = v, u
		}
		return [2]graph.NodeID{u, v}
	}
	for _, a := range g.Arcs {
		left[key(a.From, a.To)]++
	}
	for i := 1; i < len(trail); i++ {
		k := key(trail[i-1], trail[i])
		if left[k] == 0 {
			return fmt.Errorf("step %d: arc %d→%d does not exist or is used too often", i, trail[i-1], trail[i])
		}
		left[k]--
	}
	return nil
}
