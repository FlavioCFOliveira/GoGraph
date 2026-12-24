package oracle

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Domain names an input domain: a class of graphs defined by one property that
// has broken, or could break, a graph algorithm. [Generate] draws from it.
type Domain string

// The input domains.
const (
	// DomainEmpty has no vertex slot (vertices = [0]).
	DomainEmpty Domain = "empty"
	// DomainSingle has one node and no arc.
	DomainSingle Domain = "single"
	// DomainIso has isolated real nodes first, in the middle and last, so
	// Order exceeds the live count.
	DomainIso Domain = "iso"
	// DomainGhost has unused id slots, the first and the last id included.
	DomainGhost Domain = "ghost"
	// DomainLoop has a node with one self-loop, a node with two, and a node
	// whose only arc is a self-loop.
	DomainLoop Domain = "loop"
	// DomainPar has parallel arcs (2 to 4 copies), of equal and of different
	// weights.
	DomainPar Domain = "par"
	// DomainRecip has reciprocal pairs u→v, v→u.
	DomainRecip Domain = "recip"
	// DomainDisc has at least four weak components, among them a lone arc and
	// a lone self-loop. Source and Target lie in different components.
	DomainDisc Domain = "disc"
	// DomainDAG is acyclic.
	DomainDAG Domain = "dag"
	// DomainCyc is strongly connected: a Hamiltonian cycle plus random arcs.
	DomainCyc Domain = "cyc"
	// DomainNegW has at least one negative arc and no negative cycle.
	DomainNegW Domain = "negw"
	// DomainNegCycR has a negative cycle reachable from Source.
	DomainNegCycR Domain = "negcyc-r"
	// DomainNegCycU has a negative cycle, none of them reachable from Source.
	DomainNegCycU Domain = "negcyc-u"
	// DomainZeroW has many zero weights and a zero-weight cycle.
	DomainZeroW Domain = "zerow"
	// DomainNegZero has weights -0.0, which must be accepted as zero. For
	// integer weights it draws ordinary zeros.
	DomainNegZero Domain = "negzero"
	// DomainTies has many equal-cost alternatives: grids and complete graphs
	// of one weight.
	DomainTies Domain = "ties"
	// DomainBip is bipartite: left ids [0, NLeft), arcs left→right only.
	DomainBip Domain = "bip"
	// DomainDense is a complete digraph missing about a tenth of its arcs.
	DomainDense Domain = "dense"
	// DomainSparse is a random tree with random arc directions.
	DomainSparse Domain = "sparse"
	// DomainHub has one hub with an arc to and from every other node.
	DomainHub Domain = "hub"
	// DomainClassic is a named shape of internal/shapegen; [Graph.Facts]
	// holds its closed-form answers.
	DomainClassic Domain = "classic"
	// DomainOvf has integer weights near the limit of W: a path of two arcs
	// can overflow. Integer weight types only.
	DomainOvf Domain = "ovf"
	// DomainNonFinite has at least one NaN, +Inf or -Inf weight. Floating-
	// point weight types only.
	DomainNonFinite Domain = "nonfinite"
	// DomainUnsigned is a random graph over an unsigned weight type.
	DomainUnsigned Domain = "unsigned"
	// DomainBigID has at most Spec.N live nodes spread over an id space 8 to
	// 32 times larger; every other id is a ghost slot.
	DomainBigID Domain = "bigid"
)

// domainInfo is a domain and the smallest number of ids it needs.
type domainInfo struct {
	d   Domain
	min int
}

// allDomains lists every domain with the smallest number of ids it needs.
func allDomains() []domainInfo {
	return []domainInfo{
		{DomainEmpty, 0}, {DomainSingle, 1}, {DomainIso, 5}, {DomainGhost, 5}, {DomainLoop, 4},
		{DomainPar, 3}, {DomainRecip, 2}, {DomainDisc, 7}, {DomainDAG, 2}, {DomainCyc, 2},
		{DomainNegW, 2}, {DomainNegCycR, 5}, {DomainNegCycU, 5}, {DomainZeroW, 3}, {DomainNegZero, 2},
		{DomainTies, 4}, {DomainBip, 2}, {DomainDense, 2}, {DomainSparse, 2}, {DomainHub, 3},
		{DomainClassic, 4}, {DomainOvf, 3}, {DomainNonFinite, 2}, {DomainUnsigned, 2}, {DomainBigID, 2},
	}
}

// Supports reports whether [Generate] can draw d with weight type W: negative
// weights need a signed type, DomainOvf an integer, DomainNonFinite a float and
// DomainUnsigned an unsigned type.
func Supports[W Weight](d Domain) bool {
	switch d {
	case DomainNegW, DomainNegCycR, DomainNegCycU:
		return !isUnsigned[W]()
	case DomainOvf:
		return !isFloat[W]()
	case DomainNonFinite:
		return isFloat[W]()
	case DomainUnsigned:
		return isUnsigned[W]()
	default:
		return true
	}
}

// Domains returns every domain W supports except those listed in except, in a
// fixed order.
func Domains[W Weight](except ...Domain) []Domain {
	all := allDomains()
	out := make([]Domain, 0, len(all))
	for _, e := range all {
		if Supports[W](e.d) && !slices.Contains(except, e.d) {
			out = append(out, e.d)
		}
	}
	return out
}

// NonNegativeDomains returns the domains whose weights are finite, non-negative
// and free of overflow: the documented input of Dijkstra, and of every algorithm
// that ignores weights.
func NonNegativeDomains[W Weight](except ...Domain) []Domain {
	return Domains[W](append([]Domain{
		DomainNegW, DomainNegCycR, DomainNegCycU, DomainOvf, DomainNonFinite,
	}, except...)...)
}

// Spec sizes a generated graph. The zero value of a field selects the default
// its documentation states.
type Spec struct {
	// N is the target number of vertex slots (default 12). A domain that
	// needs more ids uses its own minimum; DomainClassic and DomainTies may
	// use fewer; DomainBigID spreads N live nodes over more slots.
	N int
	// AvgDegree is the mean number of random arcs per node; 0 draws it in
	// [1, 4).
	AvgDegree float64
	// Weights selects the weights of the domains that do not define their
	// own.
	Weights WeightKind
}

// SeedRand returns the generator every stored corpus graph is drawn from. It
// depends on nothing but seed, so a graph is reproducible from its seed.
func SeedRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, 0x6f7261636c65)) //nolint:gosec // deterministic test generator, not a secret
}

// gen is the state of one Generate call.
type gen[W Weight] struct {
	r    *rand.Rand
	g    *Graph[W]
	spec Spec
	w    func() W
}

// Generate draws a graph of domain d with weight type W. It is a pure function
// of r's state, d and spec. It panics when W does not support d ([Supports]) or
// d is unknown.
func Generate[W Weight](r *rand.Rand, d Domain, spec Spec) *Graph[W] {
	if !Supports[W](d) {
		panic(fmt.Sprintf("oracle: Generate: domain %q does not support weight type %T", d, *new(W)))
	}
	i := slices.IndexFunc(allDomains(), func(e domainInfo) bool { return e.d == d })
	if i < 0 {
		panic(fmt.Sprintf("oracle: Generate: unknown domain %q", d))
	}
	if spec.N == 0 {
		spec.N = 12
	}
	spec.N = max(spec.N, allDomains()[i].min)
	if spec.AvgDegree == 0 {
		spec.AvgDegree = 1 + 3*r.Float64()
	}
	b := &gen[W]{r: r, g: &Graph[W]{Domain: d}, spec: spec, w: sampler[W](r, spec.Weights, spec.N)}
	b.draw(d, spec.N)
	sortRuns(b.g.Arcs)
	b.g.Domain = d
	return b.g
}

// draw builds domain d on n ids.
func (b *gen[W]) draw(d Domain, n int) {
	switch d {
	case DomainEmpty:
	case DomainSingle:
		b.g.N = 1
	case DomainIso:
		b.core(n - 3)
		b.embed(3, 1)
	case DomainGhost:
		b.core(n - max(3, n/4))
		b.embed(max(3, n/4), 2)
	case DomainLoop:
		b.loops(n)
	case DomainPar:
		b.parallel(n)
	case DomainRecip:
		b.core(n)
		for i, a := range slices.Clone(b.g.Arcs) {
			if i == 0 || b.r.IntN(2) == 0 {
				b.arc(int(a.To), int(a.From), b.w()) //nolint:gosec // ids below N
			}
		}
	case DomainDisc:
		b.disconnected(n)
	case DomainDAG:
		b.dag(n)
	case DomainCyc:
		b.core(n)
		b.cycle(b.r.Perm(n), b.w)
	case DomainNegW:
		b.negative(n)
	case DomainNegCycR, DomainNegCycU:
		b.negativeCycle(n, d == DomainNegCycR)
	case DomainZeroW:
		b.core(n)
		for i := range b.g.Arcs {
			if b.r.IntN(5) < 3 {
				b.g.Arcs[i].W = 0
			}
		}
		b.cycle(b.r.Perm(n)[:3], func() W { return 0 })
	case DomainNegZero:
		b.core(n)
		negZero := math.Copysign(0, -1)
		for i := range b.g.Arcs {
			if i == 0 || b.r.IntN(2) == 0 {
				b.g.Arcs[i].W = W(negZero)
			}
		}
	case DomainTies:
		b.ties(n)
	case DomainBip:
		b.bipartite(n)
	case DomainDense:
		b.g.N = n
		for u := range n {
			for v := range n {
				if u != v && (b.r.IntN(10) > 0 || u+v == 1) {
					b.arc(u, v, b.w())
				}
			}
		}
	case DomainSparse:
		b.g.N = n
		p := b.r.Perm(n)
		for i := 1; i < n; i++ {
			u, v := p[i], p[b.r.IntN(i)]
			if b.r.IntN(2) == 0 {
				u, v = v, u
			}
			b.arc(u, v, b.w())
		}
	case DomainHub:
		b.core(n)
		hub := b.r.IntN(n)
		for v := range n {
			if v != hub {
				b.arc(hub, v, b.w())
				b.arc(v, hub, b.w())
			}
		}
	case DomainClassic:
		b.classic(n)
	case DomainOvf:
		b.overflow(n)
	case DomainNonFinite:
		b.core(n)
		bad := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}
		for i := range b.g.Arcs {
			if i == 0 || b.r.IntN(8) == 0 {
				b.g.Arcs[i].W = W(bad[b.r.IntN(len(bad))])
			}
		}
	case DomainUnsigned:
		b.core(n)
	case DomainBigID:
		b.core(n)
		b.embed(n*(7+b.r.IntN(25)), 2)
	}
	if d != DomainDisc && d != DomainNegCycR && d != DomainNegCycU {
		b.endpoints()
	}
}

// arc appends u→v.
func (b *gen[W]) arc(u, v int, w W) {
	b.g.Arcs = append(b.g.Arcs, Arc[W]{From: nid(u), To: nid(v), W: w})
}

// core makes the graph a random simple digraph on n ids, with at least one arc
// when n ≥ 2.
func (b *gen[W]) core(n int) {
	b.g.N = n
	if n < 2 {
		return
	}
	m := min(max(1, int(b.spec.AvgDegree*float64(n))), n*(n-1))
	seen := make(map[[2]int]bool, m)
	for range 4 * m {
		u, v := b.r.IntN(n), b.r.IntN(n)
		if u != v && !seen[[2]int{u, v}] && len(seen) < m {
			seen[[2]int{u, v}] = true
			b.arc(u, v, b.w())
		}
	}
	if len(b.g.Arcs) == 0 {
		b.arc(0, 1, b.w())
	}
}

// cycle appends the cycle through ids in order.
func (b *gen[W]) cycle(ids []int, w func() W) {
	for i, u := range ids {
		b.arc(u, ids[(i+1)%len(ids)], w())
	}
}

// embed spreads the graph over extra more ids of the given kind (1 isolated, 2
// ghost), of which one is the first id, one the last and one near the middle.
func (b *gen[W]) embed(extra, kind int) {
	total := b.g.N + extra
	kinds := make([]int, total)
	for _, i := range []int{0, total / 2, total - 1} {
		kinds[i] = kind
	}
	for left := extra - 3; left > 0; {
		if i := b.r.IntN(total); kinds[i] == 0 {
			kinds[i] = kind
			left--
		}
	}
	b.g, _ = b.g.spread(kinds)
	if kind == 1 {
		b.g.Ghost = nil
	}
}

func (b *gen[W]) loops(n int) {
	b.core(n - 1)
	b.g.N = n
	lone := n - 1
	if b.r.IntN(2) == 0 { // the loop-only node first
		lone = 0
		for i := range b.g.Arcs {
			b.g.Arcs[i].From++
			b.g.Arcs[i].To++
		}
	}
	at := b.g.Arcs[0]
	one, two := int(at.From), int(at.To) //nolint:gosec // ids below N
	b.arc(lone, lone, b.w())
	b.arc(one, one, b.w())
	b.arc(two, two, b.w())
	b.arc(two, two, b.w())
}

func (b *gen[W]) parallel(n int) {
	b.core(n)
	for i, a := range slices.Clone(b.g.Arcs) {
		if i > 1 && b.r.IntN(3) > 0 {
			continue
		}
		for range 1 + b.r.IntN(3) {
			// The first arc gets copies of its own weight, the second of
			// other weights, so both kinds occur.
			if i == 0 || (i > 1 && b.r.IntN(2) == 0) {
				b.g.Arcs = append(b.g.Arcs, a)
				continue
			}
			a.W = b.w()
			b.g.Arcs = append(b.g.Arcs, a)
		}
	}
	if len(b.g.Arcs) == 1 { // unreachable for n ≥ 3; keeps the property explicit
		b.g.Arcs = append(b.g.Arcs, b.g.Arcs[0])
	}
}

func (b *gen[W]) disconnected(n int) {
	a := 2 + b.r.IntN(max(1, (n-3)/2-1))
	b.core(a)
	first := b.g
	b.g = &Graph[W]{}
	b.core(n - 3 - a)
	b.g = first.Union(b.g)
	b.g.N, b.g.Ghost = n, nil
	b.arc(n-3, n-2, b.w())
	b.arc(n-1, n-1, b.w())
	b.g = b.g.Relabel(RandomPerm(b.r, n))
	// In the relabelled graph the last two appended arcs are the lone arc and
	// the lone loop; the first arc belongs to the first core.
	b.g.Source = b.g.Arcs[0].From
	b.g.Target = b.g.Arcs[len(b.g.Arcs)-2].To
}

func (b *gen[W]) dag(n int) {
	b.core(n)
	rank := b.r.Perm(n)
	for i, a := range b.g.Arcs {
		if rank[a.From] > rank[a.To] {
			b.g.Arcs[i].From, b.g.Arcs[i].To = a.To, a.From
		}
	}
}

// negative draws w + p(u) − p(v) with w, p ≥ 0, so every cycle has the
// non-negative weight Σw (CLRS 3e Lemma 25.1), and forces one negative arc.
func (b *gen[W]) negative(n int) {
	b.core(n)
	num, exp := scale[W](n)
	draw := func() W { return dyadic[W](b.r, 0, max(1, num/4), exp) }
	p := make([]W, n)
	for i := range p {
		p[i] = draw()
	}
	first := b.g.Arcs[0]
	p[first.To] = p[first.From] + 1
	for i, a := range b.g.Arcs {
		w := draw()
		if i == 0 {
			w = 0
		}
		b.g.Arcs[i].W = w + p[a.From] - p[a.To]
	}
}

// negativeCycle appends to a DomainNegW core a cycle of 1 to 3 ids of negative
// total weight. Arcs lead from the cycle into the core; one arc leads from
// Source to the cycle only when reachable is set.
func (b *gen[W]) negativeCycle(n int, reachable bool) {
	k := 1 + b.r.IntN(3)
	b.negative(n - k)
	b.endpoints()
	src := int(b.g.Source) //nolint:gosec // id below N
	b.g.N = n
	num, exp := scale[W](n)
	var sum W
	for i := range k {
		u, v := n-k+i, n-k+(i+1)%k
		w := dyadic[W](b.r, 0, max(1, num/8), exp)
		if i == k-1 {
			w = -sum - 1
		}
		sum += w
		b.arc(u, v, w)
	}
	b.arc(n-1, b.r.IntN(n-k), 1)
	if reachable {
		b.arc(src, n-k, 1)
	}
}

func (b *gen[W]) ties(n int) {
	w := b.w()
	if w == 0 {
		w = 1
	}
	if n <= 6 || b.r.IntN(2) == 0 {
		b.g.N = min(n, 12)
		for u := range b.g.N {
			for v := range b.g.N {
				if u != v {
					b.arc(u, v, w)
				}
			}
		}
		return
	}
	rows := 2 + b.r.IntN(max(1, int(math.Sqrt(float64(n)))-1))
	cols := n / rows
	b.g.N = rows * cols
	for i := range b.g.N {
		if (i+1)%cols != 0 {
			b.arc(i, i+1, w)
			b.arc(i+1, i, w)
		}
		if i+cols < b.g.N {
			b.arc(i, i+cols, w)
			b.arc(i+cols, i, w)
		}
	}
}

func (b *gen[W]) bipartite(n int) {
	left := 1 + b.r.IntN(n-1)
	b.g.N, b.g.NLeft = n, left
	seen := map[[2]int]bool{}
	for range max(1, int(b.spec.AvgDegree*float64(n)/2)) {
		e := [2]int{b.r.IntN(left), left + b.r.IntN(n-left)}
		if !seen[e] {
			seen[e] = true
			b.arc(e[0], e[1], b.w())
		}
	}
}

func (b *gen[W]) overflow(n int) {
	limit := maxInt[W]()
	pool := []int64{limit, limit - 1, limit / 2, limit/2 + 1, 1, 0}
	b.core(n)
	b.cycle(b.r.Perm(n), b.w)
	for i := range b.g.Arcs {
		b.g.Arcs[i].W = W(pool[b.r.IntN(len(pool))])
	}
	b.g.Arcs[0].W = W(limit)
}

// endpoints chooses Source and Target: live ids seven times in eight, and
// different whenever the graph has two nodes.
func (b *gen[W]) endpoints() {
	if b.g.N == 0 {
		return
	}
	live := b.g.Live()
	nodes := make([]graph.NodeID, 0, b.g.N)
	active := make([]graph.NodeID, 0, b.g.N)
	for i := range b.g.N {
		if len(b.g.Ghost) > 0 && b.g.Ghost[i] {
			continue
		}
		nodes = append(nodes, nid(i))
		if live[i] {
			active = append(active, nid(i))
		}
	}
	pick := func() graph.NodeID {
		if len(active) > 0 && b.r.IntN(8) > 0 {
			return active[b.r.IntN(len(active))]
		}
		return nodes[b.r.IntN(len(nodes))]
	}
	b.g.Source = pick()
	b.g.Target = pick()
	for len(nodes) > 1 && b.g.Target == b.g.Source {
		b.g.Target = nodes[b.r.IntN(len(nodes))]
	}
}
