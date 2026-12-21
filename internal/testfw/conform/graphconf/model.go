package graphconf

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// arc is one out-edge as a suite observes it: destination and weight.
type arc struct {
	dst int64
	w   float64
}

// cmpArc orders arcs by destination, then by the weight's bit pattern, so
// that -0 and +0, and NaN payloads, are distinct and totally ordered.
func cmpArc(a, b arc) int {
	if c := cmp.Compare(a.dst, b.dst); c != 0 {
		return c
	}
	return cmp.Compare(math.Float64bits(a.w), math.Float64bits(b.w))
}

// arcsString renders sorted arcs for a failure message.
func arcsString(as []arc) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, a := range as {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%d:%v", a.dst, a.w)
	}
	b.WriteByte(']')
	return b.String()
}

// model is the multiset reference of a directed multigraph: the node set and,
// per source, the weights of the edges to each destination in insertion
// order. maybe holds the endpoints of AddEdge calls refused by a bounded
// resource, which an implementation may have interned (adjlist does) or not.
type model struct {
	nodes map[int64]struct{}
	maybe map[int64]struct{}
	out   map[int64]map[int64][]float64
	size  uint64
}

func newModel() *model {
	return &model{
		nodes: map[int64]struct{}{},
		maybe: map[int64]struct{}{},
		out:   map[int64]map[int64][]float64{},
	}
}

// clone returns an independent deep copy.
func (m *model) clone() *model {
	c := &model{nodes: maps.Clone(m.nodes), maybe: maps.Clone(m.maybe), out: make(map[int64]map[int64][]float64, len(m.out)), size: m.size}
	for s, ds := range m.out {
		cd := make(map[int64][]float64, len(ds))
		for d, ws := range ds {
			cd[d] = slices.Clone(ws)
		}
		c.out[s] = cd
	}
	return c
}

func (m *model) addNode(n int64) {
	m.nodes[n] = struct{}{}
	delete(m.maybe, n)
}

func (m *model) addEdge(s, d int64, w float64) {
	m.addNode(s)
	m.addNode(d)
	ds := m.out[s]
	if ds == nil {
		ds = map[int64][]float64{}
		m.out[s] = ds
	}
	ds[d] = append(ds[d], w)
	m.size++
}

// refused records an AddEdge refused by a bounded resource: no edge, and
// endpoints that may or may not exist afterwards.
func (m *model) refused(s, d int64) {
	for _, n := range [2]int64{s, d} {
		if _, ok := m.nodes[n]; !ok {
			m.maybe[n] = struct{}{}
		}
	}
}

// weights returns the weights of the s→d edges (shared; do not modify).
func (m *model) weights(s, d int64) []float64 { return m.out[s][d] }

// removeWeight removes one s→d edge whose weight has the bit pattern of w.
func (m *model) removeWeight(s, d int64, w float64) {
	ws := m.out[s][d]
	i := slices.IndexFunc(ws, func(x float64) bool { return math.Float64bits(x) == math.Float64bits(w) })
	ws = slices.Delete(ws, i, i+1)
	if len(ws) == 0 {
		delete(m.out[s], d)
	} else {
		m.out[s][d] = ws
	}
	m.size--
}

// orderRange is the inclusive range of node counts the model admits.
func (m *model) orderRange() (lo, hi uint64) {
	return uint64(len(m.nodes)), uint64(len(m.nodes) + len(m.maybe))
}

// neighbours returns the sorted out-arcs of n.
func (m *model) neighbours(n int64) []arc {
	var as []arc
	for d, ws := range m.out[n] {
		for _, w := range ws {
			as = append(as, arc{d, w})
		}
	}
	slices.SortFunc(as, cmpArc)
	return as
}

// sources returns the sources that have at least one out-edge, sorted.
func (m *model) sources() []int64 {
	var ss []int64
	for s, ds := range m.out {
		if len(ds) > 0 {
			ss = append(ss, s)
		}
	}
	slices.Sort(ss)
	return ss
}

// destinations returns the destinations of s's out-edges, sorted.
func (m *model) destinations(s int64) []int64 {
	return slices.Sorted(maps.Keys(m.out[s]))
}

// distinctWeights reports whether the s→d edges carry more than one weight
// bit pattern, so that removing "one of them" is not a unique change.
func (m *model) distinctWeights(s, d int64) bool {
	ws := m.out[s][d]
	for _, w := range ws[min(1, len(ws)):] {
		if math.Float64bits(w) != math.Float64bits(ws[0]) {
			return true
		}
	}
	return false
}

// diffArcs compares sorted want and got and returns a description of the
// difference, or "" when they are equal as multisets.
func diffArcs(want, got []arc) string {
	if slices.EqualFunc(want, got, func(a, b arc) bool { return cmpArc(a, b) == 0 }) {
		return ""
	}
	var missing, extra []arc
	i, j := 0, 0
	for i < len(want) || j < len(got) {
		switch {
		case j == len(got) || i < len(want) && cmpArc(want[i], got[j]) < 0:
			missing = append(missing, want[i])
			i++
		case i == len(want) || cmpArc(want[i], got[j]) > 0:
			extra = append(extra, got[j])
			j++
		default:
			i++
			j++
		}
	}
	return fmt.Sprintf("got %s, want %s (missing %s, unexpected %s)", arcsString(got), arcsString(want), arcsString(missing), arcsString(extra))
}
