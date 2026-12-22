package oracle

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SSSP is a single-source shortest-path answer: Dist[v] is meaningful when
// Reached[v].
type SSSP[W Weight] struct {
	Source  graph.NodeID
	Dist    []W
	Reached []bool
}

// At returns the distance to v and whether v was reached; false for v ≥ N.
func (s *SSSP[W]) At(v graph.NodeID) (W, bool) {
	if v >= nid(len(s.Dist)) || !s.Reached[v] {
		return 0, false
	}
	return s.Dist[v], true
}

// BellmanFord returns the distances from src by the textbook algorithm: V−1
// sweeps over all arcs and a detection sweep (CLRS 3e §24.1). ok is false when a
// negative cycle is reachable from src; the distances are then meaningless. It
// ignores arcs from ids not reached. src must be below N.
func BellmanFord[W Weight](g *Graph[W], src graph.NodeID) (dist *SSSP[W], ok bool) {
	s := &SSSP[W]{Source: src, Dist: make([]W, g.N), Reached: make([]bool, g.N)}
	s.Reached[src] = true
	relax := func() bool {
		changed := false
		for _, a := range g.Arcs {
			if !s.Reached[a.From] {
				continue
			}
			if d := s.Dist[a.From] + a.W; !s.Reached[a.To] || d < s.Dist[a.To] {
				s.Dist[a.To], s.Reached[a.To] = d, true
				changed = true
			}
		}
		return changed
	}
	for range g.N - 1 {
		if !relax() {
			return s, true
		}
	}
	return s, !relax()
}

// Matrix is an all-pairs shortest-path answer over ids [0, N).
type Matrix[W Weight] struct {
	N     int
	Dist  []W
	Found []bool
}

// At returns the distance from i to j and whether j is reachable from i.
func (m *Matrix[W]) At(i, j graph.NodeID) (W, bool) {
	k := i*nid(m.N) + j
	return m.Dist[k], m.Found[k]
}

// FloydWarshall returns the all-pairs distances by the O(V³) dynamic programme
// (Floyd, CACM 5(6), 1962; CLRS 3e §25.2), every id at distance 0 from itself.
// ok is false when the graph has a negative cycle anywhere, a negative self-loop
// included; the matrix is then nil.
func FloydWarshall[W Weight](g *Graph[W]) (m *Matrix[W], ok bool) {
	n := g.N
	m = &Matrix[W]{N: n, Dist: make([]W, n*n), Found: make([]bool, n*n)}
	put := func(i, j int, d W) {
		if k := i*n + j; !m.Found[k] || d < m.Dist[k] {
			m.Dist[k], m.Found[k] = d, true
		}
	}
	negative := func() bool {
		for i := range n {
			if m.Dist[i*n+i] < 0 {
				return true
			}
		}
		return false
	}
	for i := range n {
		put(i, i, 0)
	}
	for _, a := range g.Arcs {
		put(int(a.From), int(a.To), a.W) //nolint:gosec // vertex ids below N
	}
	for k := range n {
		// Stop at the first negative diagonal entry: past it the entries
		// grow without bound and could wrap.
		if negative() {
			return nil, false
		}
		for i := range n {
			for j := range n {
				if m.Found[i*n+k] && m.Found[k*n+j] {
					put(i, j, m.Dist[i*n+k]+m.Dist[k*n+j])
				}
			}
		}
	}
	if negative() {
		return nil, false
	}
	return m, true
}

// AllPairsBellmanFord returns the all-pairs distances by one [BellmanFord] per
// source: a second reference, sharing no recurrence with Floyd–Warshall.
func AllPairsBellmanFord[W Weight](g *Graph[W]) (m *Matrix[W], ok bool) {
	m = &Matrix[W]{N: g.N}
	for s := range g.N {
		d, ok := BellmanFord(g, nid(s))
		if !ok {
			return nil, false
		}
		m.Dist = append(m.Dist, d.Dist...)
		m.Found = append(m.Found, d.Reached...)
	}
	return m, true
}

// HasNegativeCycle reports whether the graph has a negative cycle anywhere.
func HasNegativeCycle[W Weight](g *Graph[W]) bool {
	_, ok := AllPairsBellmanFord(g)
	return !ok
}

// Path is one path: its vertices, the indexes of its arcs in the graph, and its
// cost.
type Path[W Weight] struct {
	Nodes []graph.NodeID
	Arcs  []int
	Cost  W
}

// SimplePaths returns every path from src to dst that repeats no vertex,
// parallel arcs giving distinct paths, in ascending order of cost, by exhaustive
// depth-first search: the loopless k-shortest semantics. On
// [Graph.MinCollapse] it gives the semantics of Yen's algorithm (Yen,
// Management Science 17(11), 1971). The path from a vertex to itself is the
// empty one. complete is false when more than limit paths exist; the paths are
// then unusable.
func SimplePaths[W Weight](g *Graph[W], src, dst graph.NodeID, limit int) (paths []Path[W], complete bool) {
	if src >= nid(g.N) || dst >= nid(g.N) {
		return nil, true
	}
	out := g.Out()
	on := make([]bool, g.N)
	nodes := []graph.NodeID{src}
	var arcs []int
	complete = true
	var extend func(cost W)
	extend = func(cost W) {
		u := nodes[len(nodes)-1]
		if u == dst {
			if len(paths) == limit {
				complete = false
				return
			}
			paths = append(paths, Path[W]{Nodes: slices.Clone(nodes), Arcs: slices.Clone(arcs), Cost: cost})
			return
		}
		on[u] = true
		for _, k := range out[u] {
			a := g.Arcs[k]
			if on[a.To] || !complete {
				continue
			}
			nodes, arcs = append(nodes, a.To), append(arcs, k)
			extend(cost + a.W)
			nodes, arcs = nodes[:len(nodes)-1], arcs[:len(arcs)-1]
		}
		on[u] = false
	}
	extend(0)
	slices.SortStableFunc(paths, func(a, b Path[W]) int { return cmp.Compare(a.Cost, b.Cost) })
	return paths, complete
}

// Costs returns the costs of the first k paths (all of them when k is larger).
func Costs[W Weight](paths []Path[W], k int) []W {
	out := make([]W, 0, max(0, min(k, len(paths))))
	for _, p := range paths[:max(0, min(k, len(paths)))] {
		out = append(out, p.Cost)
	}
	return out
}

// ---------------------------------------------------------------------------
// Certificates.

// minArc returns the smallest weight of the arcs u→v and whether one exists.
func (g *Graph[W]) minArc(u, v graph.NodeID) (W, bool) {
	var best W
	found := false
	for _, a := range g.Arcs {
		if a.From == u && a.To == v && (!found || a.W < best) {
			best, found = a.W, true
		}
	}
	return best, found
}

// CheckSSSP verifies single-source distances and, when parent is not nil, the
// predecessor array (CLRS 3e §24.5): dist[src] = 0; exactly the ids reachable by
// a breadth-first search are found; dist[v] ≤ dist[u] + w for every arc from a
// found u (so dist is at most the true distance); and every found v is reached
// from src through tight arcs, dist[v] = dist[u] + w (so it is at least the true
// distance). With parent, the tight arcs are those of parent[v] at the minimum
// parallel weight, and parent[src] = src.
//
// It holds for signed weights without a reachable negative cycle.
func CheckSSSP[W Weight](g *Graph[W], src graph.NodeID, dist []W, parent []graph.NodeID, found []bool) error {
	if len(dist) != g.N || len(found) != g.N || (parent != nil && len(parent) != g.N) {
		return fmt.Errorf("arrays of %d, %d and %d entries for %d ids", len(dist), len(parent), len(found), g.N)
	}
	for v, hops := range Hops(g, src) {
		if found[v] != (hops >= 0) {
			return fmt.Errorf("id %d: found %t, reachable %t", v, found[v], hops >= 0)
		}
	}
	if src >= nid(g.N) {
		return nil
	}
	withParent := len(parent) > 0
	if dist[src] != 0 {
		return fmt.Errorf("dist[source %d] = %v", src, dist[src])
	}
	tight := &Graph[W]{N: g.N}
	for _, a := range g.Arcs {
		if !found[a.From] {
			continue
		}
		d := dist[a.From] + a.W
		if !(dist[a.To] <= d) { //nolint:staticcheck // QF1001: the negation also rejects NaN
			return fmt.Errorf("arc %d→%d of weight %v is not relaxed: dist %v and %v",
				a.From, a.To, a.W, dist[a.From], dist[a.To])
		}
		if d == dist[a.To] && (!withParent || (a.To != src && parent[a.To] == a.From)) {
			tight.Arcs = append(tight.Arcs, a)
		}
	}
	if withParent && parent[src] != src {
		return fmt.Errorf("parent[source %d] = %d", src, parent[src])
	}
	for v, hops := range Hops(tight, src) {
		if found[v] && hops < 0 {
			return fmt.Errorf("id %d: dist %v is not attained by a path of tight arcs from %d", v, dist[v], src)
		}
	}
	return nil
}

// CheckPath verifies that nodes is a walk from src to dst over arcs of g whose
// cost is the sum of the minimum parallel weights.
func CheckPath[W Weight](g *Graph[W], src, dst graph.NodeID, nodes []graph.NodeID, cost W) error {
	if len(nodes) == 0 || nodes[0] != src || nodes[len(nodes)-1] != dst {
		return fmt.Errorf("path %v does not lead from %d to %d", nodes, src, dst)
	}
	var sum W
	for i := 1; i < len(nodes); i++ {
		w, ok := g.minArc(nodes[i-1], nodes[i])
		if !ok {
			return fmt.Errorf("path %v: no arc %d→%d", nodes, nodes[i-1], nodes[i])
		}
		sum += w
	}
	if sum != cost {
		return fmt.Errorf("path %v costs %v, reported %v", nodes, sum, cost)
	}
	return nil
}

// CheckHopPath verifies that nodes is a walk from src to dst over arcs of g of
// exactly hops arcs.
func CheckHopPath[W Weight](g *Graph[W], src, dst graph.NodeID, nodes []graph.NodeID, hops int) error {
	unit := g.MapWeights(func(Arc[W]) W { return 1 })
	if len(nodes)-1 != hops {
		return fmt.Errorf("path %v has %d arcs, want %d", nodes, len(nodes)-1, hops)
	}
	var cost W
	for range hops {
		cost++
	}
	return CheckPath(unit, src, dst, nodes, cost)
}

// CheckAPSP verifies an all-pairs answer through its query function: At(x, x) is
// 0 and found for every id, an id without an arc is related to no other, and
// every row satisfies the [CheckSSSP] certificate, which implies the triangle
// inequality and the existence of a witness for each entry.
func CheckAPSP[W Weight](g *Graph[W], at func(i, j graph.NodeID) (W, bool)) error {
	dist, found := make([]W, g.N), make([]bool, g.N)
	for i := range g.N {
		for j := range g.N {
			dist[j], found[j] = at(nid(i), nid(j))
		}
		if err := CheckSSSP(g, nid(i), dist, nil, found); err != nil {
			return fmt.Errorf("row %d: %w", i, err)
		}
	}
	return nil
}

// SameMatrix verifies an all-pairs answer through its query function against a
// reference matrix, exactly.
func SameMatrix[W Weight](want *Matrix[W], at func(i, j graph.NodeID) (W, bool)) error {
	for i := range want.N {
		for j := range want.N {
			w, ok := want.At(nid(i), nid(j))
			d, found := at(nid(i), nid(j))
			if found != ok || (ok && d != w) {
				return fmt.Errorf("At(%d, %d) = %v, %t; want %v, %t", i, j, d, found, w, ok)
			}
		}
	}
	return nil
}

// CheckKPaths verifies the answer of a k-shortest-paths query against all paths
// in ascending cost ([SimplePaths]): min(k, len(all)) paths, costs equal to the
// first of all (the cost vector is unique although tied paths are not), and
// each answer a distinct path of all with that vertex sequence and cost.
func CheckKPaths[W Weight](all []Path[W], k int, got []Path[W]) error {
	if want := max(0, min(k, len(all))); len(got) != want {
		return fmt.Errorf("%d paths, want %d of %d", len(got), want, len(all))
	}
	return CheckKPathsPrefix(all, got)
}

// CheckKPathsPrefix is [CheckKPaths] for a truncated answer (a cancelled or
// budget-bounded query): any number of paths, forming a prefix.
func CheckKPathsPrefix[W Weight](all, got []Path[W]) error {
	if len(got) > len(all) {
		return fmt.Errorf("%d paths, only %d exist", len(got), len(all))
	}
	used := make([]bool, len(all))
	for i, p := range got {
		if p.Cost != all[i].Cost {
			return fmt.Errorf("path %d costs %v, want %v", i, p.Cost, all[i].Cost)
		}
		j := 0
		for j < len(all) && (used[j] || all[j].Cost != p.Cost || !slices.Equal(all[j].Nodes, p.Nodes)) {
			j++
		}
		if j == len(all) {
			return fmt.Errorf("path %d %v of cost %v does not exist or is repeated", i, p.Nodes, p.Cost)
		}
		used[j] = true
	}
	return nil
}
