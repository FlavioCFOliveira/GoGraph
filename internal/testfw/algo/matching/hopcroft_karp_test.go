package matching_test

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// match runs Hopcroft–Karp on g and certifies the answer.
func match[W oracle.Weight](t *testing.T, g *oracle.Graph[W], nLeft int) search.Matching {
	t.Helper()
	m, err := search.HopcroftKarpCtx(context.Background(), g.CSR(t), nLeft)
	if err != nil {
		t.Fatalf("HopcroftKarp with %d left ids: %v\n%s", nLeft, err, g)
	}
	if err := oracle.CheckMatching(g, nLeft, m.MatchL, m.MatchR, m.Size); err != nil {
		t.Fatalf("HopcroftKarp with %d left ids: %v\nmatching %+v\n%s", nLeft, err, m, g)
	}
	return m
}

// sides returns the left sizes a graph is matched with: its own bipartition,
// none, every id, and a random one.
func sides[W oracle.Weight](r *rand.Rand, g *oracle.Graph[W]) []int {
	s := []int{g.NLeft, 0, g.N, r.IntN(g.N + 1)}
	slices.Sort(s)
	return slices.Compact(s)
}

// TestMatchingOracle compares the size with Kuhn's algorithm and certifies the
// matching on every domain; the weights, non-finite ones included, are ignored.
func TestMatchingOracle(t *testing.T) {
	testfw.Begin(t)
	for _, d := range oracle.Domains[float64]() {
		t.Run(string(d), func(t *testing.T) {
			r := testfw.Begin(t).Rand()
			compared, matched, leftToLeft := 0, 0, 0
			for range testfw.AtLeast(r, 8) {
				g := oracle.Generate[float64](r, d, oracle.Spec{N: 2 + r.IntN(24)})
				for _, nLeft := range sides(r, g) {
					m := match(t, g, nLeft)
					if want := oracle.MaxMatching(g, nLeft); m.Size != want {
						t.Fatalf("HopcroftKarp with %d left ids matches %d, want %d\n%s", nLeft, m.Size, want, g)
					}
					compared++
					matched += m.Size
					for _, v := range m.MatchL {
						if v < graph.NodeID(nLeft) {
							leftToLeft++
						}
					}
				}
			}
			t.Logf("compared %d matchings with %d pairs, %d of them between two left ids", compared, matched, leftToLeft)
			if d == oracle.DomainEmpty || d == oracle.DomainSingle {
				return
			}
			if matched == 0 || leftToLeft == 0 {
				t.Errorf("vacuous: %d pairs, %d between two left ids", matched, leftToLeft)
			}
		})
	}
}

// TestMatchingMetamorphic checks the relations between the size on a graph and
// on its transformations.
func TestMatchingMetamorphic(t *testing.T) {
	r := testfw.Begin(t).Rand()
	grew, kept := 0, 0
	for i := range testfw.AtLeast(r, 80) {
		d := oracle.DomainBip
		if i%2 == 1 {
			d = testfw.Pick(r, oracle.Domains[int64](oracle.DomainEmpty, oracle.DomainBigID))
		}
		g := oracle.Generate[int64](r, d, oracle.Spec{N: 4 + r.IntN(14), AvgDegree: 1.5})
		nLeft := g.NLeft
		if nLeft == 0 {
			nLeft = 1 + r.IntN(g.N)
		}
		size := match(t, g, nLeft).Size
		same := func(what string, h *oracle.Graph[int64], left, want int) {
			t.Helper()
			if got := match(t, h, left).Size; got != want {
				t.Fatalf("%s: %d pairs, want %d (%d left ids)\n%s", what, got, want, nLeft, g)
			}
		}
		added := match(t, g.WithArcs(oracle.Arc[int64]{From: graph.NodeID(r.IntN(nLeft)), To: graph.NodeID(r.IntN(g.N))}), nLeft).Size
		switch added - size {
		case 0:
			kept++
		case 1:
			grew++
		default:
			t.Fatalf("one more arc changes the size from %d to %d\n%s", size, added, g)
		}
		same("arcs duplicated", g.Duplicate(2), nLeft, size)
		same("arcs shuffled", g.ShuffleArcs(r), nLeft, size)
		same("padded with ghost ids", g.Append(1, 2), nLeft, size)

		// Permuting ids inside each side renames both copies of every id.
		perm := make([]graph.NodeID, 0, g.N)
		perm = append(perm, oracle.RandomPerm(r, nLeft)...)
		for _, v := range oracle.RandomPerm(r, g.N-nLeft) {
			perm = append(perm, v+graph.NodeID(nLeft))
		}
		same("ids permuted within the sides", g.Relabel(perm), nLeft, size)

		// A disjoint union with the left ids of both parts moved to the front.
		h := oracle.Generate[int64](r, oracle.DomainBip, oracle.Spec{N: 3 + r.IntN(8)})
		front := make([]graph.NodeID, 0, g.N+h.N)
		at := [4]int{0, nLeft + h.NLeft, nLeft, g.N + h.NLeft} // left g, right g, left h, right h
		for v := range g.N + h.N {
			k := 0
			switch {
			case v >= g.N+h.NLeft:
				k = 3
			case v >= g.N:
				k = 2
			case v >= nLeft:
				k = 1
			}
			front = append(front, graph.NodeID(at[k]))
			at[k]++
		}
		same("disjoint union", g.Union(h).Relabel(front), nLeft+h.NLeft, size+match(t, h, h.NLeft).Size)
	}
	t.Logf("one more arc grew %d matchings and kept %d", grew, kept)
	if grew == 0 || kept == 0 {
		t.Errorf("one more arc grew %d matchings and kept %d, want both", grew, kept)
	}
}

// TestMatchingVariants compares the plain and store entry points with the Ctx
// one and checks the error contracts.
func TestMatchingVariants(t *testing.T) {
	testfw.Begin(t)
	for _, d := range []oracle.Domain{oracle.DomainEmpty, oracle.DomainBip, oracle.DomainPar, oracle.DomainLoop, oracle.DomainGhost} {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			g := oracle.Generate[int64](r, d, oracle.Spec{})
			c := g.CSR(t)
			for _, nLeft := range sides(r, g) {
				oracle.Duel(t,
					oracle.Variant[search.Matching]{Name: "HopcroftKarpCtx", Run: func(ctx context.Context) (search.Matching, error) { return search.HopcroftKarpCtx(ctx, c, nLeft) }},
					oracle.Variant[search.Matching]{Name: "HopcroftKarp", Run: func(context.Context) (search.Matching, error) { return search.HopcroftKarp(c, nLeft), nil }})
			}
			ls := oracle.LoadStore(t, env, g)
			n := ls.Graph.N
			for _, nLeft := range append(sides(r, ls.Graph), -1, n+1) {
				oracle.DuelStore(t, ls, search.ProjectOutgoing,
					func(ctx context.Context, c *csr.CSR[int64]) (search.Matching, error) {
						return search.HopcroftKarpCtx(ctx, c, nLeft)
					},
					func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, b *memtrack.Account) (search.Matching, error) {
						return search.HopcroftKarpStore(ctx, src, f, b, nLeft)
					})
			}
			onCSR := func(ctx context.Context, nLeft int) error {
				_, err := search.HopcroftKarpCtx(ctx, c, nLeft)
				return err
			}
			onStore := func(ctx context.Context, src storecsr.Source[int64], b *memtrack.Account, nLeft int) error {
				_, err := search.HopcroftKarpStore(ctx, src, storecsr.Filter{}, b, nLeft)
				return err
			}
			(&oracle.Errors{
				Name: "HopcroftKarpCtx", Ctx: func(ctx context.Context) error { return onCSR(ctx, g.N) },
				Refused: []oracle.Refusal{
					{Name: "negative left side", Want: search.ErrInvalidInput, Run: func() error { return onCSR(t.Context(), -1) }},
					{Name: "left side beyond the ids", Want: search.ErrInvalidInput, Run: func() error { return onCSR(t.Context(), g.N+1) }},
				},
			}).Check(t)
			if d == oracle.DomainEmpty {
				return
			}
			(&oracle.Errors{
				Name:   "HopcroftKarpStore",
				Ctx:    func(ctx context.Context) error { return onStore(ctx, ls.CSRSource(nil), oracle.NewAccount(t, 0), n) },
				Budget: func(ctx context.Context, b *memtrack.Account) error { return onStore(ctx, ls.CSRSource(nil), b, n) },
				Revoked: func(ctx context.Context) error {
					return onStore(ctx, ls.CSRSource(func() bool { return true }), oracle.NewAccount(t, 0), n)
				},
				Refused: []oracle.Refusal{
					{Name: "negative left side", Want: search.ErrInvalidInput, Run: func() error { return onStore(t.Context(), ls.CSRSource(nil), oracle.NewAccount(t, 0), -1) }},
					{Name: "left side beyond the ids", Want: search.ErrInvalidInput, Run: func() error { return onStore(t.Context(), ls.CSRSource(nil), oracle.NewAccount(t, 0), n+1) }},
				},
			}).Check(t)
		})
	}
}

// TestMatchingPhases checks that every phase polls the context: on a path whose
// greedy matching must be undone, one phase finds the greedy pairs, one the long
// augmenting path, and one that none is left.
func TestMatchingPhases(t *testing.T) {
	testfw.Begin(t)
	// Left i has arcs to right i and i+1, the last one only to right 0.
	const k = 6
	g := &oracle.Graph[int64]{N: 2 * k, NLeft: k}
	for i := range k - 1 {
		g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: graph.NodeID(i), To: graph.NodeID(k + i)}, oracle.Arc[int64]{From: graph.NodeID(i), To: graph.NodeID(k + i + 1)})
	}
	g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: k - 1, To: k})
	if size := match(t, g, k).Size; size != k {
		t.Fatalf("%d pairs, want %d", size, k)
	}
	c := g.CSR(t)
	oracle.CheckPolls(t, 3/oracle.GranularityOf("hopcroft-karp").Steps, func(ctx context.Context) error {
		_, err := search.HopcroftKarpCtx(ctx, c, k)
		return err
	})
}

// TestMatchingGoldens compares the size with networkx.
func TestMatchingGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "matching")
	for _, f := range files {
		t.Run(f.Name, func(t *testing.T) {
			if got, want := match(t, f.Graph(t), f.Input.NLeft).Size, f.Values.Int(t, "size"); got != want {
				t.Errorf("HopcroftKarp matches %d, networkx %d", got, want)
			}
		})
	}
	t.Logf("compared %d goldens", len(files))
}

// TestMatchingDetector proves the certificate rejects a matching with a pair
// that is not an arc, and a valid matching that is not maximum.
func TestMatchingDetector(t *testing.T) {
	r := testfw.Begin(t).Rand()
	invalid := 0
	for range 20 {
		g := oracle.Generate[int64](r, oracle.DomainBip, oracle.Spec{N: 12})
		m := match(t, g, g.NLeft)
		u := slices.IndexFunc(m.MatchL, func(v graph.NodeID) bool { return v != oracle.Unmatched })
		old := m.MatchL[u]
		clone := func() ([]graph.NodeID, []graph.NodeID) { return slices.Clone(m.MatchL), slices.Clone(m.MatchR) }

		l, right := clone()
		l[u], right[old] = oracle.Unmatched, oracle.Unmatched
		if oracle.CheckMatching(g, g.NLeft, l, right, m.Size-1) == nil {
			t.Fatalf("the certificate accepts a matching of %d pairs, the maximum is %d\n%s", m.Size-1, m.Size, g)
		}
		for v := g.NLeft; v < g.N; v++ {
			to := graph.NodeID(v)
			if m.MatchR[v] != oracle.Unmatched || slices.ContainsFunc(g.Arcs, func(a oracle.Arc[int64]) bool { return a.From == graph.NodeID(u) && a.To == to }) {
				continue
			}
			l, right := clone()
			l[u], right[old], right[to] = to, oracle.Unmatched, graph.NodeID(u)
			invalid++
			if oracle.CheckMatching(g, g.NLeft, l, right, m.Size) == nil {
				t.Fatalf("the certificate accepts the pair %d–%d, which is not an arc\n%s", u, to, g)
			}
		}
	}
	if invalid == 0 {
		t.Error("no invalid pair was tried")
	}
}
