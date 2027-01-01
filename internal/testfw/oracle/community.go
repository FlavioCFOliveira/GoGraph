package oracle

import (
	"fmt"
	"math"
	"slices"
)

// Modularity returns the modularity of a labelling in the edge view and in
// GoGraph's convention: Q = Σ_c [A_in(c)/M − γ·(D_c/M)²] over the arcs of
// g.Symmetric(), where M is their number, A_in(c) the arcs inside c and D_c the
// arcs leaving vertices of c. A self-loop is one arc there, whereas Newman's
// definition and networkx count it twice: compare with networkx on loop-free
// graphs only. It is 0 without arcs.
func Modularity[W Weight](g *Graph[W], labels []int, gamma float64) float64 {
	canon, k := CanonicalLabels(labels)
	inside, total := make([]int, k), make([]int, k)
	arcs := 0
	for _, a := range g.Arcs {
		x, y := canon[a.From], canon[a.To]
		n := 2
		if a.From == a.To {
			n = 1
		} else {
			total[y]++
		}
		total[x]++
		arcs += n
		if x == y {
			inside[x] += n
		}
	}
	if arcs == 0 {
		return 0
	}
	var q float64
	m := float64(arcs)
	for c := range k {
		q += float64(inside[c])/m - gamma*(float64(total[c])/m)*(float64(total[c])/m)
	}
	return q
}

// BestModularity returns the largest [Modularity] over every partition of the
// live ids, by enumerating restricted growth strings. The number of partitions
// is the Bell number of the live count (115 975 for 10), the largest it accepts.
// Maximising modularity is NP-hard (Brandes et al., IEEE TKDE 20(2), 2008), so
// the value bounds a heuristic from above; it is not its expected answer.
func BestModularity[W Weight](g *Graph[W], gamma float64) float64 {
	ids, _ := members(g.Live())
	if len(ids) > 10 {
		panic(fmt.Sprintf("oracle: BestModularity: %d live ids, at most 10", len(ids)))
	}
	labels := make([]int, g.N)
	for i := range labels {
		labels[i] = GhostLabel
	}
	best := math.Inf(-1)
	var place func(i, classes int)
	place = func(i, classes int) {
		if i == len(ids) {
			best = max(best, Modularity(g, labels, gamma))
			return
		}
		for c := range classes + 1 {
			labels[ids[i]] = c
			place(i+1, max(classes, c+1))
		}
	}
	place(0, 0)
	return best
}

// Singletons returns the labelling that puts every live id alone, in canonical
// numbering.
func Singletons[W Weight](g *Graph[W]) []int {
	labels := make([]int, g.N)
	n := 0
	for v, live := range g.Live() {
		labels[v] = GhostLabel
		if live {
			labels[v] = n
			n++
		}
	}
	return labels
}

// CheckPartition verifies a community assignment: [GhostLabel] exactly at the
// ids without an arc and labels in [0, k) elsewhere, every label used. With
// byFirst, labels are numbered by the smallest id of each community (Leiden);
// with connected, every community is connected in the edge view (Traag, Waltman
// and van Eck, Sci. Rep. 9:5233, 2019, guarantee of Leiden).
func CheckPartition[W Weight](g *Graph[W], labels []int, k int, byFirst, connected bool) error {
	if len(labels) != g.N {
		return fmt.Errorf("%d labels for %d ids", len(labels), g.N)
	}
	for v, live := range g.Live() {
		if (live && (labels[v] < 0 || labels[v] >= k)) || (!live && labels[v] != GhostLabel) {
			return fmt.Errorf("id %d (live %t) has label %d of %d", v, live, labels[v], k)
		}
	}
	canon, classes := CanonicalLabels(labels)
	if classes != k {
		return fmt.Errorf("%d distinct labels, k = %d", classes, k)
	}
	if byFirst && !slices.Equal(canon, labels) {
		return fmt.Errorf("labels %v are not numbered by first occurrence %v", labels, canon)
	}
	if connected {
		return checkConnectedClasses(g, canon, k)
	}
	return nil
}

// neighbourLabels returns, for id v, how often each label occurs among its
// neighbours in the edge view: once per edge, a self-loop once.
func neighbourLabels[W Weight](g *Graph[W], inc [][]int, labels []int, v int) map[int]int {
	count := map[int]int{}
	for _, k := range inc[v] {
		count[labels[g.Arcs[k].other(nid(v))]]++
	}
	return count
}

// CDLP returns the raw labels of synchronous community detection by label
// propagation after the given number of iterations, in the edge view: labels
// start as the ids; every iteration replaces all labels at once by the most
// frequent label among the neighbours, the smallest on a tie (LDBC Graphalytics
// v1.0.5, §2.3.4). An id without an arc has [GhostLabel]. The specification
// counts a self-loop twice and GoGraph's projection once; this function follows
// GoGraph.
func CDLP[W Weight](g *Graph[W], iterations int) []int {
	labels := make([]int, g.N)
	live := g.Live()
	for v := range labels {
		labels[v] = GhostLabel
		if live[v] {
			labels[v] = v
		}
	}
	inc := g.edges()
	for range iterations {
		next := slices.Clone(labels)
		for v := range labels {
			best, votes := labels[v], 0
			for l, n := range neighbourLabels(g, inc, labels, v) {
				if n > votes || (n == votes && l < best) {
					best, votes = l, n
				}
			}
			next[v] = best
		}
		labels = next
	}
	return labels
}

// CheckRAK verifies the stopping condition of asynchronous label propagation
// (Raghavan, Albert and Kumara, Phys. Rev. E 76:036106, 2007, §III): the label
// of every live id is one of the most frequent among its neighbours in the edge
// view. Labels must be raw: ids of the same weak component. The condition holds
// only for a run that stopped before its iteration cap.
func CheckRAK[W Weight](g *Graph[W], labels []int) error {
	if err := CheckRawLabels(g, labels); err != nil {
		return err
	}
	inc := g.edges()
	for v, live := range g.Live() {
		if !live {
			continue
		}
		count := neighbourLabels(g, inc, labels, v)
		for l, n := range count {
			if n > count[labels[v]] {
				return fmt.Errorf("id %d keeps label %d (%d neighbours) although %d has %d", v, labels[v], count[labels[v]], l, n)
			}
		}
	}
	return nil
}

// CheckRawLabels verifies the raw labels of any label propagation run: an id
// without an arc has [GhostLabel], every other label is an id of the same weak
// component.
func CheckRawLabels[W Weight](g *Graph[W], labels []int) error {
	if len(labels) != g.N {
		return fmt.Errorf("%d labels for %d ids", len(labels), g.N)
	}
	comp, _ := WCC(g)
	for v, l := range labels {
		switch {
		case comp[v] < 0:
			if l != GhostLabel {
				return fmt.Errorf("id %d has no arc and label %d", v, l)
			}
		case l < 0 || l >= g.N || comp[l] != comp[v]:
			return fmt.Errorf("id %d has label %d, not an id of its component", v, l)
		}
	}
	return nil
}
