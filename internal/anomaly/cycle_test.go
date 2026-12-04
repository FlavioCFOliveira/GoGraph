package anomaly

// cycle_test.go — the cycle search's distance pruning: exact, and effective.

import (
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
