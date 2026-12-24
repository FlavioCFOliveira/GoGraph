package oracle

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// Weight is the set of arc weight types, the one package search accepts. It is
// declared here so that no reference depends on package search.
type Weight interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64
}

// Arc is one directed arc of a [Graph]. It is a plain value.
type Arc[W Weight] struct {
	From, To graph.NodeID
	W        W
	// Type is the relationship type index, 0 unless [Graph.WithTypes] drew one.
	Type int
}

// Graph is the neutral arc list every generator returns and every reference
// reads: vertex ids [0, N), some of them ghost slots, and a directed multigraph
// over them. An arc's identity is its index in Arcs.
//
// The order of the arcs of one source is the run order of the CSR built from
// the graph. Treat a Graph as immutable: transformations return a new one. It is
// safe for concurrent reads.
type Graph[W Weight] struct {
	// N is the number of vertex slots: CSR.MaxNodeID of the graph's CSR.
	N int
	// Ghost marks the ids that are unused slots, not nodes; nil means none.
	Ghost []bool
	Arcs  []Arc[W]

	// Domain is the domain the graph was drawn from.
	Domain Domain
	// Source and Target are suggested endpoints for single-source and
	// point-to-point algorithms (0 on a graph without nodes).
	Source, Target graph.NodeID
	// NLeft is the size of the left side [0, NLeft) in [DomainBip].
	NLeft int
	// Facts are the closed-form answers of a [DomainClassic] shape; nil
	// otherwise, and nil after a transformation that changes them.
	Facts *Facts
}

// nid converts a vertex index to a NodeID.
func nid(i int) graph.NodeID {
	return graph.NodeID(i) //nolint:gosec // i is a vertex index in [0, N), never negative
}

// Order returns the number of declared nodes: CSR.Order.
func (g *Graph[W]) Order() int {
	n := g.N
	for _, ghost := range g.Ghost {
		if ghost {
			n--
		}
	}
	return n
}

// Live reports, per id, whether the id has an incident arc: CSR.LiveMask.
func (g *Graph[W]) Live() []bool {
	live := make([]bool, g.N)
	for _, a := range g.Arcs {
		live[a.From], live[a.To] = true, true
	}
	return live
}

// LiveCount returns the number of ids with an incident arc.
func (g *Graph[W]) LiveCount() int {
	n := 0
	for _, l := range g.Live() {
		if l {
			n++
		}
	}
	return n
}

// Out returns the arc indexes leaving each id, in run order.
func (g *Graph[W]) Out() [][]int { return g.incidence(func(a Arc[W]) graph.NodeID { return a.From }) }

// In returns the arc indexes entering each id, in ascending arc index.
func (g *Graph[W]) In() [][]int { return g.incidence(func(a Arc[W]) graph.NodeID { return a.To }) }

func (g *Graph[W]) incidence(end func(Arc[W]) graph.NodeID) [][]int {
	out := make([][]int, g.N)
	for i, a := range g.Arcs {
		out[end(a)] = append(out[end(a)], i)
	}
	return out
}

// edges returns the arc indexes incident to each id in the edge view; a loop
// appears once.
func (g *Graph[W]) edges() [][]int {
	inc := make([][]int, g.N)
	for i, a := range g.Arcs {
		inc[a.From] = append(inc[a.From], i)
		if a.From != a.To {
			inc[a.To] = append(inc[a.To], i)
		}
	}
	return inc
}

// other returns the endpoint of a that is not v (v itself for a loop).
func (a Arc[W]) other(v graph.NodeID) graph.NodeID {
	if a.From == v {
		return a.To
	}
	return a.From
}

// Build returns the CSR of the graph, assembled with csr.FromArrays only
// (independent of the adjacency list and of the store) and checked with
// CSR.Validate. Each run keeps the order of the arc list.
func (g *Graph[W]) Build() (*csr.CSR[W], error) {
	verts := make([]uint64, g.N+1)
	for i, a := range g.Arcs {
		if a.From >= nid(g.N) || a.To >= nid(g.N) {
			return nil, fmt.Errorf("oracle: arc %d (%d→%d) outside [0, %d)", i, a.From, a.To, g.N)
		}
		verts[a.From+1]++
	}
	for i := 1; i <= g.N; i++ {
		verts[i] += verts[i-1]
	}
	next := slices.Clone(verts)
	edges := make([]graph.NodeID, len(g.Arcs))
	weights := make([]W, len(g.Arcs))
	for _, a := range g.Arcs {
		edges[next[a.From]], weights[next[a.From]] = a.To, a.W
		next[a.From]++
	}
	c := csr.FromArrays(verts, edges, weights, uint64(nid(g.Order())), uint64(len(edges)))
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("oracle: generated CSR: %w", err)
	}
	return c, nil
}

// CSR is [Graph.Build], failing t on an error.
func (g *Graph[W]) CSR(t testing.TB) *csr.CSR[W] {
	t.Helper()
	c, err := g.Build()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// FromCSR returns the arc list of c in run order, so that a projection of the
// store can be compared with its model. A CSR does not say which ids are ghost
// slots, so Ghost is nil and Order is N.
func FromCSR[W Weight](c *csr.CSR[W]) *Graph[W] {
	verts, edges, weights := c.VerticesSlice(), c.EdgesSlice(), c.WeightsSlice()
	g := &Graph[W]{N: len(verts) - 1, Arcs: make([]Arc[W], 0, len(edges))}
	for u := range g.N {
		for k := verts[u]; k < verts[u+1]; k++ {
			a := Arc[W]{From: nid(u), To: edges[k]}
			if weights != nil {
				a.W = weights[k]
			}
			g.Arcs = append(g.Arcs, a)
		}
	}
	return g
}

// SameArcs returns an error unless a and b have the same id space and the same
// multiset of weighted arcs.
func SameArcs[W Weight](a, b *Graph[W]) error {
	if a.N != b.N {
		return fmt.Errorf("id spaces differ: %d and %d", a.N, b.N)
	}
	if len(a.Arcs) != len(b.Arcs) {
		return fmt.Errorf("arc counts differ: %d and %d", len(a.Arcs), len(b.Arcs))
	}
	x, y := slices.Clone(a.Arcs), slices.Clone(b.Arcs)
	order := func(p, q Arc[W]) int {
		return cmp.Or(cmp.Compare(p.From, q.From), cmp.Compare(p.To, q.To), cmp.Compare(p.W, q.W))
	}
	slices.SortFunc(x, order)
	slices.SortFunc(y, order)
	for i := range x {
		if order(x[i], y[i]) != 0 {
			return fmt.Errorf("arc multisets differ at %d→%d (%v) and %d→%d (%v)",
				x[i].From, x[i].To, x[i].W, y[i].From, y[i].To, y[i].W)
		}
	}
	return nil
}

// String renders the graph for a failure message: the id space, the ghost
// slots, and one "from→to:weight" item per arc with the weight as a hexadecimal
// float, which loses nothing.
func (g *Graph[W]) String() string {
	b := fmt.Appendf(nil, "%s n=%d src=%d dst=%d ghosts=[", g.Domain, g.N, g.Source, g.Target)
	for i, ghost := range g.Ghost {
		if ghost {
			b = fmt.Appendf(b, " %d", i)
		}
	}
	b = append(b, " ] arcs=["...)
	for _, a := range g.Arcs {
		b = fmt.Appendf(b, " %d→%d:%s", a.From, a.To, strconv.FormatFloat(float64(a.W), 'x', -1, 64))
	}
	return string(append(b, " ]"...))
}

// ---------------------------------------------------------------------------
// Transformations. Each returns a new graph and leaves the receiver unchanged.

// Clone returns a deep copy.
func (g *Graph[W]) Clone() *Graph[W] {
	h := *g
	h.Ghost = slices.Clone(g.Ghost)
	h.Arcs = slices.Clone(g.Arcs)
	return &h
}

// with returns a copy of g holding arcs, without the closed-form facts.
func (g *Graph[W]) with(arcs []Arc[W]) *Graph[W] {
	h := *g
	h.Ghost = slices.Clone(g.Ghost)
	h.Arcs, h.Facts = arcs, nil
	return &h
}

// scan returns the arcs in the order an ascending scan of the CSR yields them.
func (g *Graph[W]) scan() []Arc[W] {
	arcs := slices.Clone(g.Arcs)
	slices.SortStableFunc(arcs, func(a, b Arc[W]) int { return cmp.Compare(a.From, b.From) })
	return arcs
}

// sortRuns orders arcs by (from, to), ties keeping their order: the run order
// of every CSR the csr package builds without handles.
func sortRuns[W Weight](arcs []Arc[W]) {
	slices.SortStableFunc(arcs, func(a, b Arc[W]) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
	})
}

// Reverse returns the graph with every arc reversed, in the run order of
// CSR.BuildReverse.
func (g *Graph[W]) Reverse() *Graph[W] {
	arcs := g.scan()
	for i := range arcs {
		arcs[i].From, arcs[i].To = arcs[i].To, arcs[i].From
	}
	sortRuns(arcs)
	h := g.with(arcs)
	h.Facts = g.Facts // facts describe the undirected reading
	return h
}

// Symmetric returns S(g), the arc list of CSR.BuildSymmetric in its run order:
// each non-loop arc and its mirror, each self-loop once, nothing merged.
func (g *Graph[W]) Symmetric() *Graph[W] {
	arcs := make([]Arc[W], 0, 2*len(g.Arcs))
	for _, a := range g.scan() {
		arcs = append(arcs, a)
		if a.From != a.To {
			m := a
			m.From, m.To = a.To, a.From
			arcs = append(arcs, m)
		}
	}
	sortRuns(arcs)
	h := g.with(arcs)
	h.Facts = g.Facts
	return h
}

// WithArcs returns the graph with extra arcs appended.
func (g *Graph[W]) WithArcs(extra ...Arc[W]) *Graph[W] {
	return g.with(append(slices.Clone(g.Arcs), extra...))
}

// WithoutArc returns the graph without arc i.
func (g *Graph[W]) WithoutArc(i int) *Graph[W] {
	return g.with(slices.Delete(slices.Clone(g.Arcs), i, i+1))
}

// Duplicate returns the graph with every arc present k ≥ 1 times.
func (g *Graph[W]) Duplicate(k int) *Graph[W] {
	arcs := make([]Arc[W], 0, k*len(g.Arcs))
	for _, a := range g.Arcs {
		for range k {
			arcs = append(arcs, a)
		}
	}
	return g.with(arcs)
}

// ShuffleArcs returns the graph with its arc list permuted, which changes the
// CSR's run order and nothing else.
func (g *Graph[W]) ShuffleArcs(r *rand.Rand) *Graph[W] {
	h := g.Clone()
	r.Shuffle(len(h.Arcs), func(i, j int) { h.Arcs[i], h.Arcs[j] = h.Arcs[j], h.Arcs[i] })
	return h
}

// Relabel returns the graph with id i renamed perm[i]; perm must be a
// permutation of [0, N). [RandomPerm] draws one.
func (g *Graph[W]) Relabel(perm []graph.NodeID) *Graph[W] {
	if len(perm) != g.N {
		panic(fmt.Sprintf("oracle: Relabel: permutation of %d ids on a graph of %d", len(perm), g.N))
	}
	h := g.Clone()
	for i := range h.Arcs {
		h.Arcs[i].From, h.Arcs[i].To = perm[h.Arcs[i].From], perm[h.Arcs[i].To]
	}
	for i := range g.Ghost {
		h.Ghost[perm[i]] = g.Ghost[i]
	}
	if g.N > 0 {
		h.Source, h.Target = perm[g.Source], perm[g.Target]
	}
	h.NLeft = 0
	return h
}

// RandomPerm returns a uniformly random permutation of [0, n) as ids.
func RandomPerm(r *rand.Rand, n int) []graph.NodeID {
	p := make([]graph.NodeID, n)
	for i, v := range r.Perm(n) {
		p[i] = nid(v)
	}
	return p
}

// Union returns the disjoint union of g and h; the ids of h are shifted by g.N.
func (g *Graph[W]) Union(h *Graph[W]) *Graph[W] {
	u := g.with(slices.Clone(g.Arcs))
	u.N = g.N + h.N
	u.Ghost = make([]bool, u.N)
	copy(u.Ghost, g.Ghost)
	copy(u.Ghost[g.N:], h.Ghost)
	off := nid(g.N)
	for _, a := range h.Arcs {
		a.From, a.To = a.From+off, a.To+off
		u.Arcs = append(u.Arcs, a)
	}
	u.NLeft = 0
	return u
}

// Append returns the graph with iso isolated nodes and then ghosts ghost slots
// after the last id. Results on the original ids must not change (except where
// Order enters the formula) and the new ids must carry the ghost convention.
func (g *Graph[W]) Append(iso, ghosts int) *Graph[W] {
	h := g.Clone()
	h.N = g.N + iso + ghosts
	h.Ghost = make([]bool, h.N)
	copy(h.Ghost, g.Ghost)
	for i := g.N + iso; i < h.N; i++ {
		h.Ghost[i] = true
	}
	return h
}

// Interleave returns the graph with iso isolated nodes and ghosts ghost slots
// inserted at random positions of the id space, and the order-preserving map
// from old to new ids.
func (g *Graph[W]) Interleave(r *rand.Rand, iso, ghosts int) (*Graph[W], []graph.NodeID) {
	total := g.N + iso + ghosts
	kind := make([]int, total) // 0 original, 1 isolated, 2 ghost
	for i := range iso {
		kind[i] = 1
	}
	for i := range ghosts {
		kind[iso+i] = 2
	}
	r.Shuffle(total, func(i, j int) { kind[i], kind[j] = kind[j], kind[i] })
	return g.spread(kind)
}

// spread re-embeds g into len(kind) ids: the k-th 0 of kind receives id k of g,
// a 1 is an isolated node and a 2 a ghost slot.
func (g *Graph[W]) spread(kind []int) (*Graph[W], []graph.NodeID) {
	h := g.Clone()
	h.N = len(kind)
	h.Ghost = make([]bool, len(kind))
	at := make([]graph.NodeID, 0, g.N)
	for i, k := range kind {
		switch k {
		case 0:
			h.Ghost[i] = len(g.Ghost) > 0 && g.Ghost[len(at)]
			at = append(at, nid(i))
		case 2:
			h.Ghost[i] = true
		}
	}
	for i := range h.Arcs {
		h.Arcs[i].From, h.Arcs[i].To = at[h.Arcs[i].From], at[h.Arcs[i].To]
	}
	if g.N > 0 {
		h.Source, h.Target = at[g.Source], at[g.Target]
	}
	h.NLeft = 0
	return h, at
}

// MapWeights returns the graph with weight f(a) on every arc a.
func (g *Graph[W]) MapWeights(f func(a Arc[W]) W) *Graph[W] {
	h := g.Clone()
	for i, a := range g.Arcs {
		h.Arcs[i].W = f(a)
	}
	return h
}

// Reweight returns the graph with weight w + p(from) − p(to) on every arc:
// Johnson's reweighting, under which every s→t path cost changes by
// p(s) − p(t) (Johnson, JACM 24(1), 1977; CLRS 3e Lemma 25.1).
func (g *Graph[W]) Reweight(p []W) *Graph[W] {
	return g.MapWeights(func(a Arc[W]) W { return a.W + p[a.From] - p[a.To] })
}

// Subdivide returns the graph with arc i split at a new last vertex into arcs
// of weights w and Arcs[i].W − w. Distances between the original ids do not
// change when w and the remainder are non-negative.
func (g *Graph[W]) Subdivide(i int, w W) *Graph[W] {
	h := g.Append(1, 0)
	h.Facts = nil
	mid := nid(g.N)
	rest := Arc[W]{From: mid, To: g.Arcs[i].To, W: g.Arcs[i].W - w, Type: g.Arcs[i].Type}
	h.Arcs[i].To, h.Arcs[i].W = mid, w
	h.Arcs = append(h.Arcs, rest)
	return h
}

// MinCollapse returns the simple digraph (self-loops kept) in which parallel
// arcs are replaced by one of minimum weight: the graph Yen's algorithm and the
// networkx DiGraph goldens read.
func (g *Graph[W]) MinCollapse() *Graph[W] {
	arcs := slices.Clone(g.Arcs)
	slices.SortStableFunc(arcs, func(a, b Arc[W]) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.W, b.W))
	})
	arcs = slices.CompactFunc(arcs, func(a, b Arc[W]) bool { return a.From == b.From && a.To == b.To })
	return g.with(arcs)
}

// Simple returns the graph without self-loops and parallel arcs, keeping the
// first arc of each ordered pair, or of each unordered pair when undirected is
// set: the input form of the goldens networkx defines on simple graphs only.
func (g *Graph[W]) Simple(undirected bool) *Graph[W] {
	seen := make(map[[2]graph.NodeID]bool, len(g.Arcs))
	arcs := make([]Arc[W], 0, len(g.Arcs))
	for _, a := range g.Arcs {
		k := [2]graph.NodeID{a.From, a.To}
		if undirected && a.To < a.From {
			k = [2]graph.NodeID{a.To, a.From}
		}
		if a.From == a.To || seen[k] {
			continue
		}
		seen[k] = true
		arcs = append(arcs, a)
	}
	h := g.with(arcs)
	h.Facts = g.Facts
	return h
}

// WithTypes returns the graph with a relationship type in [0, types) drawn for
// every arc.
func (g *Graph[W]) WithTypes(r *rand.Rand, types int) *Graph[W] {
	h := g.Clone()
	for i := range h.Arcs {
		h.Arcs[i].Type = r.IntN(types)
	}
	return h
}

// Convert returns the graph with every weight converted to V. Converting a
// [DomainOvf] graph to int64 gives a reference that cannot wrap.
func Convert[V, W Weight](g *Graph[W]) *Graph[V] {
	h := &Graph[V]{
		N: g.N, Ghost: slices.Clone(g.Ghost), Arcs: make([]Arc[V], len(g.Arcs)), Domain: g.Domain,
		Source: g.Source, Target: g.Target, NLeft: g.NLeft, Facts: g.Facts,
	}
	for i, a := range g.Arcs {
		h.Arcs[i] = Arc[V]{From: a.From, To: a.To, W: V(a.W), Type: a.Type}
	}
	return h
}
