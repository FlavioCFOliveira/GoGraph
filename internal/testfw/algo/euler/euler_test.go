package euler_test

import (
	"context"
	"errors"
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

// form is one reading of a graph, directed or undirected, with its entry points
// and its reference.
type form struct {
	name       string
	undirected bool
	plain      func(*csr.CSR[int64]) ([]graph.NodeID, error)
	ctx        func(context.Context, *csr.CSR[int64]) ([]graph.NodeID, error)
	store      func(context.Context, storecsr.Source[int64], storecsr.Filter, *memtrack.Account) ([]graph.NodeID, error)
	verdict    func(*oracle.Graph[int64]) oracle.EulerVerdict
	proj       search.Projection
}

func forms() []form {
	return []form{
		{
			name: "Hierholzer", plain: search.Hierholzer[int64], ctx: search.HierholzerCtx[int64],
			store: search.HierholzerStore[int64], verdict: oracle.DirectedEuler[int64], proj: search.ProjectOutgoing,
		},
		{
			name: "HierholzerUndirected", undirected: true, plain: search.HierholzerUndirected[int64],
			ctx: search.HierholzerUndirectedCtx[int64], store: search.HierholzerUndirectedStore[int64],
			verdict: oracle.UndirectedEuler[int64], proj: search.ProjectUndirected,
		},
	}
}

// csr returns the CSR the form runs on: the arcs of g, or their symmetric
// projection.
func (f *form) csr(t *testing.T, g *oracle.Graph[int64]) *csr.CSR[int64] {
	t.Helper()
	c := g.CSR(t)
	if f.undirected {
		return c.BuildSymmetric()
	}
	return c
}

// tally counts the judged answers by outcome.
type tally struct{ circuits, open, refused int }

// judge verifies the answer on g against the verdict want.
func (f *form) judge(t *testing.T, g *oracle.Graph[int64], want oracle.EulerVerdict, n *tally) []graph.NodeID {
	t.Helper()
	trail, err := f.ctx(context.Background(), f.csr(t, g))
	if !want.Trail {
		n.refused++
		if !errors.Is(err, search.ErrNoEulerian) || trail != nil {
			t.Fatalf("%s: trail %v, error %v, want ErrNoEulerian\n%s", f.name, trail, err, g)
		}
		return nil
	}
	if err != nil {
		t.Fatalf("%s: %v, but a trail exists\n%s", f.name, err, g)
	}
	if err := oracle.CheckTrail(g, trail, f.undirected); err != nil {
		t.Fatalf("%s: trail %v: %v\n%s", f.name, trail, err, g)
	}
	first, last := trail[0], trail[len(trail)-1]
	if (first == last) != want.Circuit {
		t.Fatalf("%s: trail %v, want closed %t\n%s", f.name, trail, want.Circuit, g)
	}
	if !want.Circuit && !f.undirected && first != want.Start {
		t.Fatalf("%s: the trail starts at %d, want %d\n%s", f.name, first, want.Start, g)
	}
	if want.Circuit {
		n.circuits++
		k := len(trail) / 2
		rotated := append(slices.Clone(trail[k:]), trail[1:k+1]...)
		if err := oracle.CheckTrail(g, rotated, f.undirected); err != nil {
			t.Fatalf("%s: the rotated circuit %v: %v\n%s", f.name, rotated, err, g)
		}
	} else {
		n.open++
	}
	return trail
}

// walk returns the graph of the arcs of a random walk of steps arcs over n ids,
// with self-loops and parallel arcs, in random order: it has an Euler trail. The
// walk returns to its start when closed is set.
func walk(r *rand.Rand, n, steps int, closed bool) *oracle.Graph[int64] {
	g := &oracle.Graph[int64]{N: n}
	start := graph.NodeID(r.IntN(n))
	at := start
	for i := range steps {
		next := graph.NodeID(r.IntN(n))
		if closed && i == steps-1 {
			next = start
		}
		g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: at, To: next, W: int64(i)})
		at = next
	}
	return g.ShuffleArcs(r)
}

// flip turns about half of the arcs round: the undirected reading is unchanged.
func flip(r *rand.Rand, g *oracle.Graph[int64]) *oracle.Graph[int64] {
	h := g.Clone()
	for i, a := range h.Arcs {
		if r.IntN(2) == 0 {
			h.Arcs[i].From, h.Arcs[i].To = a.To, a.From
		}
	}
	return h
}

// TestEulerWalks judges both forms on Eulerian graphs built from walks, and on
// near misses: one arc less, one more, two circuits apart.
func TestEulerWalks(t *testing.T) {
	testfw.Begin(t)
	for _, f := range forms() {
		t.Run(f.name, func(t *testing.T) {
			r := testfw.Begin(t).Rand()
			var built, near tally
			for i := range testfw.AtLeast(r, 150) {
				g := walk(r, 1+r.IntN(9), 1+r.IntN(30), i%2 == 0)
				if f.undirected {
					g = flip(r, g)
				}
				if r.IntN(2) == 0 {
					g, _ = g.Interleave(r, 1+r.IntN(2), 1+r.IntN(3))
				}
				want := f.verdict(g)
				if !want.Trail || (i%2 == 0 && !want.Circuit) {
					t.Fatalf("the reference finds no trail in the arcs of a walk: %+v\n%s", want, g)
				}
				f.judge(t, g, want, &built)
				extra := oracle.Arc[int64]{From: graph.NodeID(r.IntN(g.N)), To: graph.NodeID(r.IntN(g.N))}
				for _, h := range []*oracle.Graph[int64]{
					g.WithoutArc(r.IntN(len(g.Arcs))), g.WithArcs(extra), g.WithArcs(extra, extra),
					g.Union(walk(r, 3, 1+r.IntN(6), true)),
				} {
					f.judge(t, h, f.verdict(h), &near)
				}
			}
			t.Logf("walks %+v, near misses %+v", built, near)
			if built.circuits == 0 || built.open == 0 || near.circuits == 0 || near.open == 0 || near.refused == 0 {
				t.Errorf("an outcome was never exercised: walks %+v, near misses %+v", built, near)
			}
		})
	}
}

// TestEulerDomains judges both forms on small graphs of every domain.
func TestEulerDomains(t *testing.T) {
	testfw.Begin(t)
	for _, d := range oracle.Domains[int64]() {
		t.Run(string(d), func(t *testing.T) {
			r := testfw.Begin(t).Rand()
			var n tally
			for range testfw.AtLeast(r, 15) {
				g := oracle.Generate[int64](r, d, oracle.Spec{N: 2 + r.IntN(5)})
				for _, f := range forms() {
					f.judge(t, g, f.verdict(g), &n)
				}
			}
			t.Logf("%+v", n)
			if n.circuits+n.open+n.refused == 0 {
				t.Error("nothing was compared")
			}
		})
	}
}

// TestEulerCases pins the outcome of the shapes the contract singles out,
// independently of the reference.
func TestEulerCases(t *testing.T) {
	testfw.Begin(t)
	circuit, none := oracle.EulerVerdict{Trail: true, Circuit: true}, oracle.EulerVerdict{}
	open := func(start graph.NodeID) oracle.EulerVerdict { return oracle.EulerVerdict{Trail: true, Start: start} }
	for _, c := range []struct {
		name                 string
		n                    int
		arcs                 [][2]graph.NodeID
		directed, undirected oracle.EulerVerdict
	}{
		{"empty", 0, nil, none, none},
		{"no arc", 3, nil, none, none},
		{"one loop", 1, [][2]graph.NodeID{{0, 0}}, circuit, circuit},
		{"three loops", 2, [][2]graph.NodeID{{1, 1}, {1, 1}, {1, 1}}, circuit, circuit},
		{"loops at both ends of an arc", 2, [][2]graph.NodeID{{1, 0}, {0, 0}, {1, 1}}, open(1), open(1)},
		{"loop apart from an arc", 3, [][2]graph.NodeID{{0, 1}, {2, 2}}, none, none},
		{"two circuits apart", 4, [][2]graph.NodeID{{0, 1}, {1, 0}, {2, 3}, {3, 2}}, none, none},
		{"two arcs apart", 4, [][2]graph.NodeID{{0, 1}, {2, 3}}, none, none},
		{"two circuits sharing an id", 3, [][2]graph.NodeID{{1, 0}, {0, 1}, {1, 2}, {2, 1}}, circuit, circuit},
		{"three imbalanced ids", 3, [][2]graph.NodeID{{0, 1}, {0, 2}}, none, open(1)},
		{"star of three", 4, [][2]graph.NodeID{{0, 1}, {2, 0}, {0, 3}}, none, none},
		{"parallel pair", 2, [][2]graph.NodeID{{0, 1}, {0, 1}}, none, circuit},
		{"three parallel arcs, one reversed", 2, [][2]graph.NodeID{{0, 1}, {0, 1}, {1, 0}}, open(0), open(0)},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := &oracle.Graph[int64]{N: c.n}
			for _, a := range c.arcs {
				g.Arcs = append(g.Arcs, oracle.Arc[int64]{From: a[0], To: a[1]})
			}
			var n tally
			for _, f := range forms() {
				want := c.directed
				if f.undirected {
					want = c.undirected
				}
				f.judge(t, g, want, &n)
			}
		})
	}
}

// TestEulerMetamorphic checks that transformations keep the outcome.
func TestEulerMetamorphic(t *testing.T) {
	testfw.Begin(t)
	for _, f := range forms() {
		t.Run(f.name, func(t *testing.T) {
			r := testfw.Begin(t).Rand()
			var n tally
			for i := range testfw.AtLeast(r, 60) {
				g := walk(r, 2+r.IntN(6), 1+r.IntN(16), i%3 == 0)
				switch i % 8 {
				case 0:
					g = g.WithoutArc(r.IntN(len(g.Arcs)))
				case 4: // no trail joins two components
					g = g.Union(walk(r, 3, 1+r.IntN(4), true))
				}
				trail, err := f.plain(f.csr(t, g))
				if err != nil && !errors.Is(err, search.ErrNoEulerian) {
					t.Fatalf("%s: %v\n%s", f.name, err, g)
				}
				// The outcome production itself reports on g, not the
				// reference's, is what must be kept.
				want := oracle.EulerVerdict{Trail: err == nil}
				if err == nil {
					want.Circuit, want.Start = trail[0] == trail[len(trail)-1], trail[0]
				}
				moved := func(at func(graph.NodeID) graph.NodeID) oracle.EulerVerdict {
					v := want
					if v.Trail {
						v.Start = at(v.Start)
					}
					return v
				}
				same := func(v graph.NodeID) graph.NodeID { return v }
				perm := oracle.RandomPerm(r, g.N)
				spread, at := g.Interleave(r, 2, 3)
				reversed := moved(same)
				if reversed.Trail {
					reversed.Start = trail[len(trail)-1]
				}
				f.judge(t, g.Reverse(), reversed, &n)
				f.judge(t, g.ShuffleArcs(r), moved(same), &n)
				f.judge(t, g.Append(1, 2), moved(same), &n)
				f.judge(t, g.Relabel(perm), moved(func(v graph.NodeID) graph.NodeID { return perm[v] }), &n)
				f.judge(t, spread, moved(func(v graph.NodeID) graph.NodeID { return at[v] }), &n)
				if f.undirected && want.Trail {
					// Every degree of the doubled graph is even.
					f.judge(t, g.Duplicate(2), oracle.EulerVerdict{Trail: true, Circuit: true}, &n)
				}
			}
			t.Logf("%+v", n)
			if n.circuits == 0 || n.open == 0 || n.refused == 0 {
				t.Errorf("an outcome was never exercised: %+v", n)
			}
		})
	}
}

// TestEulerVariants compares the plain and the store entry points with the Ctx
// one, and checks the store error contract, on graphs with self-loops.
func TestEulerVariants(t *testing.T) {
	testfw.Begin(t)
	for _, f := range forms() {
		for _, c := range []struct {
			name string
			draw func(r *rand.Rand) *oracle.Graph[int64]
		}{
			{"circuit", func(r *rand.Rand) *oracle.Graph[int64] {
				g, _ := walk(r, 5, 12, true).WithArcs(oracle.Arc[int64]{}).Interleave(r, 0, 3)
				return g
			}},
			{"open", func(r *rand.Rand) *oracle.Graph[int64] {
				return walk(r, 5, 12, false).WithArcs(oracle.Arc[int64]{From: 4, To: 4})
			}},
			{"loop", func(r *rand.Rand) *oracle.Graph[int64] {
				return oracle.Generate[int64](r, oracle.DomainLoop, oracle.Spec{N: 6})
			}},
			{"empty", func(r *rand.Rand) *oracle.Graph[int64] {
				return oracle.Generate[int64](r, oracle.DomainEmpty, oracle.Spec{})
			}},
		} {
			t.Run(f.name+"/"+c.name, func(t *testing.T) {
				env := testfw.Begin(t)
				g := c.draw(env.Rand())
				cs := f.csr(t, g)
				oracle.Duel(t,
					oracle.Variant[[]graph.NodeID]{Name: "Ctx", Run: func(ctx context.Context) ([]graph.NodeID, error) { return f.ctx(ctx, cs) }},
					oracle.Variant[[]graph.NodeID]{Name: "plain", Run: func(context.Context) ([]graph.NodeID, error) { return f.plain(cs) }})
				ls := oracle.LoadStore(t, env, g)
				oracle.DuelStore(t, ls, f.proj, f.ctx, f.store)
				run := func(ctx context.Context, src storecsr.Source[int64], b *memtrack.Account) error {
					_, err := f.store(ctx, src, storecsr.Filter{}, b)
					return err
				}
				if want := f.verdict(ls.Graph); !want.Trail {
					if err := run(t.Context(), ls.CSRSource(nil), oracle.NewAccount(t, 0)); !errors.Is(err, search.ErrNoEulerian) {
						t.Errorf("%sStore: error %v, want ErrNoEulerian", f.name, err)
					}
					return
				}
				(&oracle.Errors{
					Name:   f.name + "Store",
					Ctx:    func(ctx context.Context) error { return run(ctx, ls.CSRSource(nil), oracle.NewAccount(t, 0)) },
					Budget: func(ctx context.Context, b *memtrack.Account) error { return run(ctx, ls.CSRSource(nil), b) },
					Revoked: func(ctx context.Context) error {
						return run(ctx, ls.CSRSource(func() bool { return true }), oracle.NewAccount(t, 0))
					},
				}).Check(t)
			})
		}
	}
}

// TestEulerGoldens compares both forms with networkx.
func TestEulerGoldens(t *testing.T) {
	testfw.Begin(t)
	var n tally
	for _, file := range golden.LoadFamily(t, "euler") {
		t.Run(file.Name, func(t *testing.T) {
			// The weights are irrelevant to a trail and may not be integers.
			g := oracle.Convert[int64](file.Graph(t))
			for _, f := range forms() {
				key := "directed"
				if f.undirected {
					key = "undirected"
				}
				want := oracle.EulerVerdict{Trail: file.Values.Bool(t, key+"_trail"), Circuit: file.Values.Bool(t, key+"_circuit")}
				want.Start = f.verdict(g).Start // networkx does not report it
				f.judge(t, g, want, &n)
			}
		})
	}
	t.Logf("%+v", n)
	if n.circuits == 0 || n.open == 0 || n.refused == 0 {
		t.Errorf("an outcome was never exercised: %+v", n)
	}
}

// TestEulerErrors checks cancellation, its granularity, and the refusal of an
// asymmetric CSR by the undirected form.
func TestEulerErrors(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const arcs = 5000
	long := walk(r, 40, arcs, true)
	apart := walk(r, 4, 5, true).Union(walk(r, 4, 5, true))
	for _, f := range forms() {
		c, disconnected := f.csr(t, long), f.csr(t, apart)
		run := func(c *csr.CSR[int64]) func(context.Context) error {
			return func(ctx context.Context) error { _, err := f.ctx(ctx, c); return err }
		}
		// Only the length of the trail reveals that the arcs lie apart, so the
		// walk, which polls, comes first.
		(&oracle.Errors{Name: f.name, Ctx: run(c), Terminal: run(disconnected), TerminalErr: search.ErrNoEulerian}).Check(t)
		// Every arc is entered once and every trail vertex left once.
		oracle.CheckPolls(t, (2*arcs+1)/oracle.GranularityOf("hierholzer").Steps, run(c))
	}
	for name, g := range map[string]*oracle.Graph[int64]{
		"one arc":               {N: 2, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}}},
		"directed cycle":        {N: 3, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 1, To: 2}, {From: 2, To: 0}}},
		"a twin missing of two": {N: 2, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 0, To: 1}, {From: 1, To: 0}}},
	} {
		if trail, err := search.HierholzerUndirected(g.CSR(t)); !errors.Is(err, search.ErrNoEulerian) || trail != nil {
			t.Errorf("asymmetric CSR (%s): trail %v, error %v, want ErrNoEulerian", name, trail, err)
		}
	}
}

// TestEulerDetector proves the certificate rejects a trail that uses one arc
// twice and misses another.
func TestEulerDetector(t *testing.T) {
	testfw.Begin(t)
	g := &oracle.Graph[int64]{N: 3, Arcs: []oracle.Arc[int64]{{From: 0, To: 1}, {From: 0, To: 2}, {From: 1, To: 0}, {From: 2, To: 0}}}
	for _, f := range forms() {
		var n tally
		trail := f.judge(t, g, oracle.EulerVerdict{Trail: true, Circuit: true}, &n)
		broken := slices.Clone(trail)
		at := slices.Index(broken, 2)
		broken[at] = 1 // 0 1 0 2 0 or 0 2 0 1 0 becomes 0 1 0 1 0
		if err := oracle.CheckTrail(g, broken, f.undirected); err == nil {
			t.Errorf("%s: the certificate accepts %v, which uses an arc twice\n%s", f.name, broken, g)
		}
	}
}
