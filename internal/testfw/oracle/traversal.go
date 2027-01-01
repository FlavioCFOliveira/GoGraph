package oracle

import (
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Visit is one call of a traversal's visit function.
type Visit struct {
	Node  graph.NodeID
	Depth int
}

// BFS returns the visit sequence of the textbook FIFO breadth-first search from
// src, arcs in run order (CLRS 3e §22.2). It is empty for src ≥ N.
func BFS[W Weight](g *Graph[W], src graph.NodeID) []Visit {
	if src >= nid(g.N) {
		return nil
	}
	out := g.Out()
	seen := make([]bool, g.N)
	seen[src] = true
	queue := []Visit{{Node: src}}
	for i := 0; i < len(queue); i++ {
		for _, k := range out[queue[i].Node] {
			if v := g.Arcs[k].To; !seen[v] {
				seen[v] = true
				queue = append(queue, Visit{Node: v, Depth: queue[i].Depth + 1})
			}
		}
	}
	return queue
}

// DFS returns the visit sequence of the recursive DFS-VISIT from src, arcs in
// run order, with the depth in the DFS tree (CLRS 3e §22.3). It is empty for
// src ≥ N.
func DFS[W Weight](g *Graph[W], src graph.NodeID) []Visit {
	if src >= nid(g.N) {
		return nil
	}
	out := g.Out()
	seen := make([]bool, g.N)
	var seq []Visit
	var visit func(u graph.NodeID, depth int)
	visit = func(u graph.NodeID, depth int) {
		seen[u] = true
		seq = append(seq, Visit{Node: u, Depth: depth})
		for _, k := range out[u] {
			if v := g.Arcs[k].To; !seen[v] {
				visit(v, depth+1)
			}
		}
	}
	visit(src, 0)
	return seq
}

// Depths returns the depth of each id in [0, n) in a visit sequence, -1 for an
// id not visited.
func Depths(n int, visits []Visit) []int {
	d := make([]int, n)
	for i := range d {
		d[i] = -1
	}
	for _, v := range visits {
		d[v.Node] = v.Depth
	}
	return d
}

// Hops returns the hop distances from src, -1 for an unreachable id.
func Hops[W Weight](g *Graph[W], src graph.NodeID) []int { return Depths(g.N, BFS(g, src)) }

// AllHops returns the hop distance matrix, [src][dst], -1 when unreachable.
func AllHops[W Weight](g *Graph[W]) [][]int {
	m := make([][]int, g.N)
	for i := range m {
		m[i] = Hops(g, nid(i))
	}
	return m
}

// MaxLevelWidth returns the largest number of nodes at one depth of a visit
// sequence: the work of one level, the unit of the per-level cancellation bound.
func MaxLevelWidth(visits []Visit) int {
	width := map[int]int{}
	most := 0
	for _, v := range visits {
		width[v.Depth]++
		most = max(most, width[v.Depth])
	}
	return most
}

// SCC returns the strongly connected components of the live ids, by mutual
// reachability (u and v are together iff each reaches the other). Members and
// components are in ascending order of id.
func SCC[W Weight](g *Graph[W]) [][]graph.NodeID {
	reach := AllHops(g)
	live := g.Live()
	done := make([]bool, g.N)
	var out [][]graph.NodeID
	for u := range g.N {
		if done[u] || !live[u] {
			continue
		}
		var class []graph.NodeID
		for v := u; v < g.N; v++ {
			if live[v] && reach[u][v] >= 0 && reach[v][u] >= 0 {
				done[v] = true
				class = append(class, nid(v))
			}
		}
		out = append(out, class)
	}
	return out
}

// WCC returns the weak-component label of each id in GoGraph's numbering — the
// rank of the component's smallest id, [GhostLabel] for an id without an arc —
// and the number of components, by union-find over the arc list.
func WCC[W Weight](g *Graph[W]) (labels []int, k int) {
	uf := newUnionFind(g.N)
	for _, a := range g.Arcs {
		uf.union(a.From, a.To)
	}
	live := g.Live()
	root := make([]int, g.N)
	for i := range root {
		root[i] = GhostLabel
		if live[i] {
			root[i] = uf.find(i)
		}
	}
	return CanonicalLabels(root)
}

// unionFind is a disjoint-set forest over [0, n) (CLRS 3e §21.3).
type unionFind struct{ parent []int }

func newUnionFind(n int) *unionFind {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	return &unionFind{parent: p}
}

func (u *unionFind) find(x int) int {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

// union merges the sets of a and b and reports whether they were distinct.
func (u *unionFind) union(a, b graph.NodeID) bool {
	x, y := u.find(int(a)), u.find(int(b)) //nolint:gosec // vertex ids below N
	if x == y {
		return false
	}
	u.parent[max(x, y)] = min(x, y)
	return true
}

// IsAcyclic reports whether the graph has no directed cycle, a self-loop being
// one, by three-colour depth-first search (CLRS 3e Lemma 22.11).
func IsAcyclic[W Weight](g *Graph[W]) bool {
	out := g.Out()
	colour := make([]uint8, g.N) // 0 white, 1 grey, 2 black
	var visit func(u graph.NodeID) bool
	visit = func(u graph.NodeID) bool {
		colour[u] = 1
		for _, k := range out[u] {
			v := g.Arcs[k].To
			if colour[v] == 1 || (colour[v] == 0 && !visit(v)) {
				return false
			}
		}
		colour[u] = 2
		return true
	}
	for u := range g.N {
		if colour[u] == 0 && !visit(nid(u)) {
			return false
		}
	}
	return true
}

// Eccentricities returns, in the edge view, the eccentricity of every id of the
// component of the lowest live id, and -1 elsewhere.
func Eccentricities[W Weight](g *Graph[W]) []int {
	ecc := make([]int, g.N)
	for i := range ecc {
		ecc[i] = -1
	}
	first := slices.Index(g.Live(), true)
	if first < 0 {
		return ecc
	}
	s := g.Symmetric()
	for _, v := range BFS(s, nid(first)) {
		seq := BFS(s, v.Node)
		ecc[v.Node] = seq[len(seq)-1].Depth
	}
	return ecc
}

// Diameter returns, in the edge view, the diameter of the component of the
// lowest live id — the value search.Diameter documents — and 0 without arcs, by
// a breadth-first search from every vertex of that component.
func Diameter[W Weight](g *Graph[W]) int { return max(0, slices.Max(append(Eccentricities(g), 0))) }

// ---------------------------------------------------------------------------
// Certificates.

// CheckBFS verifies a breadth-first visit sequence from src without
// recomputing distances (the layer certificate): src first at depth 0; no id
// twice; depths non-decreasing in call order; for every arc u→v with u visited, v
// visited and d[v] ≤ d[u]+1; every visited v ≠ src has an in-arc from some u with
// d[u] = d[v]−1. Together these force d to be the hop distance.
func CheckBFS[W Weight](g *Graph[W], src graph.NodeID, visits []Visit) error {
	if src >= nid(g.N) {
		if len(visits) > 0 {
			return fmt.Errorf("source %d is out of range but %d nodes were visited", src, len(visits))
		}
		return nil
	}
	if len(visits) == 0 || visits[0] != (Visit{Node: src}) {
		return fmt.Errorf("the first visit is not the source %d at depth 0", src)
	}
	d := make([]int, g.N)
	for i := range d {
		d[i] = -1
	}
	last := 0
	for i, v := range visits {
		switch {
		case v.Node >= nid(g.N):
			return fmt.Errorf("visit %d: id %d outside [0, %d)", i, v.Node, g.N)
		case d[v.Node] >= 0:
			return fmt.Errorf("visit %d: id %d visited twice", i, v.Node)
		case v.Depth < last:
			return fmt.Errorf("visit %d: depth %d after depth %d", i, v.Depth, last)
		}
		d[v.Node], last = v.Depth, v.Depth
	}
	tight := make([]bool, g.N)
	for _, a := range g.Arcs {
		if d[a.From] < 0 {
			continue
		}
		if d[a.To] < 0 || d[a.To] > d[a.From]+1 {
			return fmt.Errorf("arc %d→%d: depths %d and %d", a.From, a.To, d[a.From], d[a.To])
		}
		tight[a.To] = tight[a.To] || d[a.To] == d[a.From]+1
	}
	for _, v := range visits[1:] {
		if !tight[v.Node] {
			return fmt.Errorf("id %d at depth %d has no predecessor at depth %d", v.Node, v.Depth, v.Depth-1)
		}
	}
	return nil
}

// CheckDFS verifies a complete depth-first visit sequence from src for any
// order of the arcs of a node (CLRS 3e §22.3, the parenthesis structure): no id
// twice; a node at depth d > 0 is entered from the node at depth d−1 of the
// current root-to-node stack over an arc; a node leaves the stack only when all
// its out-neighbours are visited.
func CheckDFS[W Weight](g *Graph[W], src graph.NodeID, visits []Visit) error {
	if src >= nid(g.N) {
		if len(visits) > 0 {
			return fmt.Errorf("source %d is out of range but %d nodes were visited", src, len(visits))
		}
		return nil
	}
	if len(visits) == 0 || visits[0] != (Visit{Node: src}) {
		return fmt.Errorf("the first visit is not the source %d at depth 0", src)
	}
	out := g.Out()
	seen := make([]bool, g.N)
	leave := func(stack []graph.NodeID) error {
		for _, u := range stack {
			for _, k := range out[u] {
				if v := g.Arcs[k].To; !seen[v] {
					return fmt.Errorf("id %d was left before its neighbour %d was visited", u, v)
				}
			}
		}
		return nil
	}
	var stack []graph.NodeID
	for i, v := range visits {
		if v.Node >= nid(g.N) || seen[v.Node] {
			return fmt.Errorf("visit %d: id %d is out of range or visited twice", i, v.Node)
		}
		if v.Depth > len(stack) || (i > 0 && v.Depth < 1) {
			return fmt.Errorf("visit %d: id %d at depth %d with a stack of %d", i, v.Node, v.Depth, len(stack))
		}
		if err := leave(stack[v.Depth:]); err != nil {
			return fmt.Errorf("visit %d: %w", i, err)
		}
		stack = stack[:v.Depth]
		if i > 0 && !g.hasArc(stack[v.Depth-1], v.Node) {
			return fmt.Errorf("visit %d: no arc from the stack top %d to %d", i, stack[v.Depth-1], v.Node)
		}
		seen[v.Node] = true
		stack = append(stack, v.Node)
	}
	return leave(stack)
}

// hasArc reports whether an arc u→v exists.
func (g *Graph[W]) hasArc(u, v graph.NodeID) bool {
	return slices.ContainsFunc(g.Arcs, func(a Arc[W]) bool { return a.From == u && a.To == v })
}

// CheckTopologicalOrder verifies that order is a permutation of the live ids in
// which every arc leads forwards. A graph that has such an order is acyclic, so
// it also certifies the absence of a cycle.
func CheckTopologicalOrder[W Weight](g *Graph[W], order []graph.NodeID) error {
	pos := make([]int, g.N)
	live := g.Live()
	for i, v := range order {
		if v >= nid(g.N) || !live[v] || pos[v] != 0 {
			return fmt.Errorf("position %d: id %d is out of range, has no arc, or occurs twice", i, v)
		}
		pos[v] = i + 1
	}
	if n := g.LiveCount(); len(order) != n {
		return fmt.Errorf("the order holds %d ids, the graph has %d live ids", len(order), n)
	}
	for _, a := range g.Arcs {
		if pos[a.From] >= pos[a.To] {
			return fmt.Errorf("arc %d→%d leads backwards", a.From, a.To)
		}
	}
	return nil
}

// CheckSCC verifies a list of strongly connected components: a partition of the
// live ids into non-empty classes; every class strongly connected (its first
// member reaches every member, and is reached by it, inside the class); and the
// condensation acyclic, so no class can be extended (Tarjan 1972; CLRS 3e
// Lemma 22.13).
func CheckSCC[W Weight](g *Graph[W], classes [][]graph.NodeID) error {
	label, err := LabelsOf(g.N, classes)
	if err != nil {
		return err
	}
	for v, live := range g.Live() {
		if live != (label[v] >= 0) {
			return fmt.Errorf("id %d: live %t, in class %d", v, live, label[v])
		}
	}
	inner := g.with(slices.DeleteFunc(slices.Clone(g.Arcs), func(a Arc[W]) bool { return label[a.From] != label[a.To] }))
	for _, h := range []*Graph[W]{inner, inner.Reverse()} {
		for c, class := range classes {
			if n := len(BFS(h, class[0])); n != len(class) {
				return fmt.Errorf("class %d %v is not strongly connected: %d of %d members reached from %d",
					c, class, n, len(class), class[0])
			}
		}
	}
	quotient := &Graph[W]{N: len(classes)}
	for _, a := range g.Arcs {
		if x, y := label[a.From], label[a.To]; x != y {
			quotient.Arcs = append(quotient.Arcs, Arc[W]{From: nid(x), To: nid(y)})
		}
	}
	if !IsAcyclic(quotient) {
		return fmt.Errorf("the condensation of %v has a cycle: two classes belong together", classes)
	}
	return nil
}

// CheckWCC verifies a weak-component labelling in GoGraph's convention: -1
// exactly at the ids without an arc; equal labels at both ends of every arc;
// labels numbered by first occurrence; and k classes, each connected (so no two
// components share a label).
func CheckWCC[W Weight](g *Graph[W], labels []int, k int) error {
	if len(labels) != g.N {
		return fmt.Errorf("%d labels for %d ids", len(labels), g.N)
	}
	for v, live := range g.Live() {
		if live != (labels[v] >= 0) || (!live && labels[v] != GhostLabel) {
			return fmt.Errorf("id %d: live %t, label %d", v, live, labels[v])
		}
	}
	for _, a := range g.Arcs {
		if labels[a.From] != labels[a.To] {
			return fmt.Errorf("arc %d→%d joins labels %d and %d", a.From, a.To, labels[a.From], labels[a.To])
		}
	}
	canon, classes := CanonicalLabels(labels)
	if classes != k {
		return fmt.Errorf("%d distinct labels, k = %d", classes, k)
	}
	if !slices.Equal(canon, labels) {
		return fmt.Errorf("labels %v are not numbered by first occurrence %v", labels, canon)
	}
	return checkConnectedClasses(g, labels, k)
}

// checkConnectedClasses verifies that each class of a canonical labelling
// induces a connected subgraph in the edge view.
func checkConnectedClasses[W Weight](g *Graph[W], labels []int, k int) error {
	size := make([]int, k)
	first := make([]int, k)
	for v := len(labels) - 1; v >= 0; v-- {
		if l := labels[v]; l >= 0 {
			size[l]++
			first[l] = v
		}
	}
	inner := g.with(slices.DeleteFunc(slices.Clone(g.Arcs), func(a Arc[W]) bool {
		return labels[a.From] != labels[a.To]
	})).Symmetric()
	for l := range k {
		if n := len(BFS(inner, nid(first[l]))); n != size[l] {
			return fmt.Errorf("class %d is not connected: %d of %d members reached from %d", l, n, size[l], first[l])
		}
	}
	return nil
}

// CheckClosure verifies a transitive closure through its query function: every
// id below N, a ghost slot included, reaches itself; distinct ids are related
// exactly when a breadth-first search relates them; ids ≥ N are unrelated.
func CheckClosure[W Weight](g *Graph[W], reachable func(u, v graph.NodeID) bool) error {
	hops := AllHops(g)
	for u := range g.N + 1 {
		for v := range g.N + 1 {
			want := u < g.N && v < g.N && hops[u][v] >= 0
			if got := reachable(nid(u), nid(v)); got != want {
				return fmt.Errorf("Reachable(%d, %d) = %t, want %t", u, v, got, want)
			}
		}
	}
	return nil
}

// CheckDiameterBounds verifies the result of a possibly cancelled diameter run
// against the true diameter d: lo ≤ d ≤ hi, and lo = d = hi when exact. A run
// cancelled before its first sweep reports (0, 0, false).
func CheckDiameterBounds(lo, hi int, exact bool, d int) error {
	switch {
	case exact && (lo != d || hi != d):
		return fmt.Errorf("exact diameter [%d, %d], want %d", lo, hi, d)
	case !exact && lo == 0 && hi == 0:
		return nil
	case lo > d || hi < d:
		return fmt.Errorf("bounds [%d, %d] exclude the diameter %d", lo, hi, d)
	}
	return nil
}
