package anomaly

// cycle_test.go — the cycle search's distance pruning: exact, and effective.

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

// referenceCycles is the UNPRUNED search findCycles performed before distance
// pruning was added, kept verbatim in shape as the oracle the pruned search must
// match: same cycles, same order, same truncation.
func referenceCycles(g *DSG) ([][]Edge, bool) {
	var (
		out       [][]Edge
		seen      = make(map[string]struct{}, 16)
		truncated bool
	)
	for _, comp := range sccs(g) {
		if len(comp) == 1 && !hasSelfPath(g, comp[0]) {
			continue
		}
		in := make(map[TxID]struct{}, len(comp))
		for _, id := range comp {
			in[id] = struct{}{}
		}
		for _, start := range comp {
			if len(out) >= maxCyclesExamined {
				return out, true
			}
			path := make([]Edge, 0, maxCycleLength)
			onPath := map[TxID]bool{start: true}
			var walk func(cur TxID)
			walk = func(cur TxID) {
				if truncated || len(out) >= maxCyclesExamined {
					truncated = len(out) >= maxCyclesExamined
					return
				}
				if len(path) >= maxCycleLength {
					return
				}
				for _, e := range g.Out[cur] {
					if _, ok := in[e.To]; !ok || e.To < start {
						continue
					}
					if e.To == start {
						path = append(path, e)
						if key := cycleKey(path); key != "" {
							if _, dup := seen[key]; !dup {
								seen[key] = struct{}{}
								out = append(out, slices.Clone(path))
							}
						}
						path = path[:len(path)-1]
						if len(out) >= maxCyclesExamined {
							truncated = true
							return
						}
						continue
					}
					if onPath[e.To] {
						continue
					}
					onPath[e.To] = true
					path = append(path, e)
					walk(e.To)
					path = path[:len(path)-1]
					onPath[e.To] = false
					if truncated {
						return
					}
				}
			}
			walk(start)
			if truncated {
				return out, true
			}
		}
	}
	return out, truncated
}

// newDSG builds a DSG from an edge list, sorting each node's edges by target and
// kind so traversal order is deterministic, as BuildDSG guarantees.
func newDSG(n int, edges []Edge) *DSG {
	g := &DSG{Out: make(map[TxID][]Edge, n)}
	for i := 1; i <= n; i++ {
		g.Nodes = append(g.Nodes, TxID(i))
	}
	for _, e := range edges {
		g.Out[e.From] = append(g.Out[e.From], e)
	}
	for _, es := range g.Out {
		slices.SortFunc(es, func(a, b Edge) int {
			if a.To != b.To {
				return int(a.To) - int(b.To)
			}
			return int(a.Dep) - int(b.Dep)
		})
	}
	return g
}

// TestFindCyclesMatchesUnprunedSearch proves the pruning is EXACT: on seeded
// random multigraphs, from sparse to dense enough to hit the cycle bound, the
// pruned search returns the same cycles in the same order with the same
// truncation flag as the unpruned oracle.
func TestFindCyclesMatchesUnprunedSearch(t *testing.T) {
	t.Parallel()
	deps := []Dep{WW, WR, RW}
	keys := []string{"a", "b"}
	truncatedSeen := 0
	for seed := range uint64(48) {
		rng := rand.New(rand.NewPCG(seed, 2341)) //nolint:gosec // deterministic, seeded test input
		n := 6 + rng.IntN(9)                     // 6..14 transactions
		p := 0.10 + float64(seed%6)*0.08         // 0.10..0.50 edge density
		var edges []Edge
		for i := 1; i <= n; i++ {
			for j := 1; j <= n; j++ {
				if i == j || rng.Float64() >= p {
					continue
				}
				edges = append(edges, Edge{From: TxID(i), To: TxID(j), Dep: deps[rng.IntN(3)], Key: keys[rng.IntN(2)]})
				if rng.IntN(8) == 0 { // a parallel edge of another kind
					edges = append(edges, Edge{From: TxID(i), To: TxID(j), Dep: deps[rng.IntN(3)], Key: keys[rng.IntN(2)]})
				}
			}
		}
		g := newDSG(n, edges)
		got, gotTrunc := findCycles(g)
		want, wantTrunc := referenceCycles(g)
		if gotTrunc != wantTrunc || !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d (n=%d, p=%.2f): pruned search diverged from the unpruned oracle: "+
				"%d cycles truncated=%v, want %d cycles truncated=%v", seed, n, p, len(got), gotTrunc, len(want), wantTrunc)
		}
		if wantTrunc {
			truncatedSeen++
		}
	}
	// The equivalence must also hold AT the bound, where the order in which
	// cycles are emitted decides which ones are reported.
	if truncatedSeen == 0 {
		t.Fatal("no seed reached the cycle bound; the truncation path of the equivalence is untested")
	}
}

// TestFindCyclesPrunesUnclosablePaths is the regression test for the 1262 s
// `internal/anomaly` CI run: the unpruned search walked every simple path of up
// to maxCycleLength edges in a component, however few could close.
//
// The graph is one strongly connected component: start node 1 fans into
// `layers` complete layers of `width` nodes each, and the last layer returns to
// 1 only through a chain longer than maxCycleLength, so none of the
// width^layers fan paths closes. Two short return edges add exactly 1+width
// cycles. The unpruned search explores on the order of layers*width^7 paths
// and took 41.6 s here without -race on an Apple M4; the pruned search never
// enters the fan and takes about a millisecond under -race.
func TestFindCyclesPrunesUnclosablePaths(t *testing.T) {
	t.Parallel()
	const width, layers, chain = 16, 7, maxCycleLength + 1
	next := TxID(2)
	layer := make([][]TxID, layers)
	for l := range layer {
		for range width {
			layer[l] = append(layer[l], next)
			next++
		}
	}
	var edges []Edge
	add := func(from, to TxID) { edges = append(edges, Edge{From: from, To: to, Dep: RW, Key: "a"}) }
	for _, v := range layer[0] {
		add(1, v)
	}
	for l := 1; l < layers; l++ {
		for _, u := range layer[l-1] {
			for _, v := range layer[l] {
				add(u, v)
			}
		}
	}
	prev := TxID(0)
	for i := range chain {
		c := next
		next++
		if i == 0 {
			for _, u := range layer[layers-1] {
				add(u, c)
			}
		} else {
			add(prev, c)
		}
		prev = c
	}
	add(prev, 1)
	add(layer[0][0], 1) // closes 1 -> L0[0] -> 1
	add(layer[1][0], 1) // closes 1 -> L0[j] -> L1[0] -> 1, for every j
	g := newDSG(int(next-1), edges)

	t0 := time.Now()
	cycles, truncated := findCycles(g)
	elapsed := time.Since(t0)

	if truncated {
		t.Fatalf("search truncated with %d cycles; want exhaustive", len(cycles))
	}
	if len(cycles) != 1+width {
		t.Fatalf("found %d cycles, want %d", len(cycles), 1+width)
	}
	// The bound is three orders of magnitude above the pruned cost (well under
	// 10 ms even under -race) and far below the unpruned one, so it detects the
	// regression without depending on host speed.
	if elapsed > 5*time.Second {
		t.Fatalf("findCycles took %v on a graph whose fan paths cannot close; "+
			"the search is exploring paths the distance bound should prune", elapsed)
	}
	t.Logf("%d cycles in %v", len(cycles), elapsed)
}

// ring builds the edges of one cycle 1 -> 2 -> ... -> len(deps) -> 1, edge i
// carrying deps[i].
func ring(deps ...Dep) []Edge {
	n := len(deps)
	edges := make([]Edge, n)
	for i, d := range deps {
		edges[i] = Edge{From: TxID(i + 1), To: TxID(i + 2), Dep: d, Key: "k"}
	}
	edges[n-1].To = 1
	return edges
}

// repeat returns n copies of d.
func repeat(d Dep, n int) []Dep { return slices.Repeat([]Dep{d}, n) }

// TestWitnessFindsCyclesBeyondTheLengthBound pins rmp #3229: a cycle longer
// than maxCycleLength is invisible to the enumeration, so the witness search
// must find it and name it — and must still name a long write skew as the
// permitted G2-item rather than as a violation.
//
// Each long ring is checked twice. ALONE, the enumeration reports nothing in
// the component. BESIDE a short write skew (1 -rw-> x -rw-> 1) in the same
// component, the enumeration reports that permitted cycle, so only the search
// for the ring's own phenomenon can report the ring.
func TestWitnessFindsCyclesBeyondTheLengthBound(t *testing.T) {
	t.Parallel()
	long := maxCycleLength + 4
	cases := []struct {
		name string
		deps []Dep
		want Phenomenon
	}{
		{"G0 write ring", repeat(WW, long), G0},
		{"G1c information ring", append([]Dep{WR}, repeat(WW, long-1)...), G1c},
		{"G-single stale read", append([]Dep{RW, WR}, repeat(WW, long-2)...), GSingle},
		{"G-nonadjacent", append([]Dep{RW, WW, RW}, repeat(WW, long-3)...), GNonadjacent},
		{"write skew", append([]Dep{RW, RW}, repeat(WW, long-2)...), G2Item},
	}
	for _, tc := range cases {
		for _, beside := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/beside_short_write_skew=%v", tc.name, beside), func(t *testing.T) {
				t.Parallel()
				n := len(tc.deps)
				edges := ring(tc.deps...)
				if beside {
					x := TxID(n + 1)
					edges = append(edges, Edge{From: 1, To: x, Dep: RW, Key: "s"}, Edge{From: x, To: 1, Dep: RW, Key: "s"})
					n++
				}
				g := newDSG(n, edges)
				enumerated, truncated := findCycles(g)
				if truncated || len(enumerated) != map[bool]int{false: 0, true: 1}[beside] {
					t.Fatalf("enumeration found %d cycles (truncated=%v); the ring must lie beyond its bound",
						len(enumerated), truncated)
				}
				got, undecided := witnessCycles(g, enumerated)
				if undecided {
					t.Fatal("witness search is undecided on simple cycles")
				}
				if beside && tc.want == G2Item {
					// The component already has a reported cycle and no
					// forbidden one exists, so nothing may be added.
					if len(got) != 0 {
						t.Fatalf("witness search reported %v beside a permitted write skew; want nothing", got)
					}
					return
				}
				if len(got) != 1 || len(got[0]) != len(tc.deps) {
					t.Fatalf("witness search returned %v; want the one %d-edge ring", got, len(tc.deps))
				}
				if p := cycleType(got[0]); p != tc.want {
					t.Fatalf("witness named %s, want %s", p, tc.want)
				}
			})
		}
	}
}

// TestWitnessPrefersTheMostSpecificName pins the order of the witness searches:
// when the shortest cycle through an rw edge is G-nonadjacent but a longer one
// through the same edge is G-single, the report must still carry G-single, the
// name that says one stale read is the whole cause.
//
// Both cycles run through 1 -rw-> 2 and exceed maxCycleLength: the G-single one
// returns over ww edges only (13 edges), the G-nonadjacent one through a second,
// non-adjacent rw edge (11 edges).
func TestWitnessPrefersTheMostSpecificName(t *testing.T) {
	t.Parallel()
	edges := []Edge{{From: 1, To: 2, Dep: RW, Key: "a"}}
	chain := func(dep Dep, ids ...TxID) {
		for i := 1; i < len(ids); i++ {
			edges = append(edges, Edge{From: ids[i-1], To: ids[i], Dep: dep, Key: "b"})
		}
	}
	chain(WW, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 1)
	chain(WW, 2, 20)
	chain(RW, 20, 21)
	chain(WW, 21, 22, 23, 24, 25, 26, 27, 28, 1)
	g := newDSG(28, edges)
	enumerated, truncated := findCycles(g)
	if truncated || len(enumerated) != 0 {
		t.Fatalf("enumeration found %d cycles (truncated=%v); both must lie beyond its bound", len(enumerated), truncated)
	}
	got, undecided := witnessCycles(g, enumerated)
	if undecided {
		t.Fatal("witness search is undecided on simple cycles")
	}
	for _, c := range got {
		if cycleType(c) == GSingle && len(c) == 13 {
			return
		}
	}
	t.Fatalf("witness search returned %v; want the 13-edge G-single cycle", got)
}

// TestWitnessSearchIsExact checks witnessCycles against the exhaustive oracle on
// seeded random graphs of at most 7 transactions, where referenceCycles
// enumerates every simple cycle because none is longer than maxCycleLength.
//
// For each graph the witness search alone (no enumerated cycles) must report a
// cycle of G0, G1c and G-single exactly when one exists. It must report
// G-nonadjacent exactly when one exists and no other forbidden cycle does, and
// it must report some cycle exactly when the graph has one. It must never be
// undecided. A 400,000-graph run of the same check found no exception.
func TestWitnessSearchIsExact(t *testing.T) {
	t.Parallel()
	deps := []Dep{WW, WR, RW, RW} // rw twice: the G2 phenomena need several
	for seed := range uint64(4000) {
		rng := rand.New(rand.NewPCG(seed, 3229)) //nolint:gosec // deterministic, seeded test input
		n := 3 + rng.IntN(5)
		p := 0.15 + rng.Float64()*0.4
		var edges []Edge
		for i := 1; i <= n; i++ {
			for j := 1; j <= n; j++ {
				if i != j && rng.Float64() < p {
					edges = append(edges, Edge{From: TxID(i), To: TxID(j), Dep: deps[rng.IntN(len(deps))], Key: "k"})
				}
			}
		}
		g := newDSG(n, edges)
		all, _ := referenceCycles(g)
		want := map[Phenomenon]bool{}
		for _, c := range all {
			want[cycleType(c)] = true
		}
		got, undecided := witnessCycles(g, nil)
		have := map[Phenomenon]bool{}
		for _, c := range got {
			have[cycleType(c)] = true
		}
		otherForbidden := want[G0] || want[G1c] || want[GSingle]
		if undecided || want[G0] != have[G0] || want[G1c] != have[G1c] || want[GSingle] != have[GSingle] ||
			(!otherForbidden && want[GNonadjacent] != have[GNonadjacent]) || (len(all) > 0) != (len(got) > 0) {
			t.Fatalf("seed %d: witness search reported %v (undecided=%v); the oracle has %v\nedges: %v",
				seed, have, undecided, want, edges)
		}
	}
}
