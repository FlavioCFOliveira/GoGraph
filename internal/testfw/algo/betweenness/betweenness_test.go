package betweenness_test

import (
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// judge requires got to match the exact scores, and to be exactly 0 where they
// are: an id on no shortest path adds only zeros.
func judge(want []*big.Rat, got []float64) error {
	if err := oracle.WithinRat(want, got, ratTol); err != nil {
		return err
	}
	zeros := make([]float64, len(got))
	for v, x := range got {
		if want[v].Sign() != 0 {
			zeros[v] = x
		}
	}
	return oracle.WithinAbs(zeros, got, 0)
}

// at returns the reference scores moved to the ids place maps them to; the other
// ids of [0, n) score 0.
func at(ref []*big.Rat, n int, place func(v int) graph.NodeID) []*big.Rat {
	out := make([]*big.Rat, n)
	for i := range out {
		out[i] = new(big.Rat)
	}
	for v, x := range ref {
		out[place(v)] = x
	}
	return out
}

func positives(v []*big.Rat) int {
	n := 0
	for _, x := range v {
		if x.Sign() > 0 {
			n++
		}
	}
	return n
}

// TestReference compares the serial algorithms with the exact rational reference
// on every domain, together with the relations the definition implies.
func TestReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, k := range kernels() {
		t.Run(k.name, func(t *testing.T) {
			compared, positive := 0, 0
			check := func(what string, g *oracle.Graph[float64], c *csr.CSR[float64], want []*big.Rat) []float64 {
				t.Helper()
				got, err := k.serial(c)
				must(t, what, g, err)
				must(t, what, g, judge(want, got))
				compared++
				positive += min(1, positives(want))
				return got
			}
			for _, d := range k.domains {
				for range testfw.AtLeast(r, 4) {
					g := k.draw(env, d, 4, 12)
					ref := k.reference(g)
					base := check(string(d), g, g.CSR(t), ref)
					if !k.weighted {
						must(t, "certificate", g, oracle.CheckBetweenness(g, base))
					}

					check("reversed", g, g.CSR(t).BuildReverse(), ref)
					if !k.weighted {
						// k copies multiply every count of paths of length d by
						// k^d. Tied weighted paths may differ in length.
						check("duplicated arcs", g, g.Duplicate(testfw.IntBetween(r, 2, 4)).CSR(t), ref)
					}
					check("shuffled runs", g, g.ShuffleArcs(r).CSR(t), ref)
					perm := oracle.RandomPerm(r, g.N)
					check("relabelled", g, g.Relabel(perm).CSR(t), at(ref, g.N, func(v int) graph.NodeID { return perm[v] }))
					padded, place := g.Interleave(r, testfw.IntBetween(r, 0, 3), testfw.IntBetween(r, 1, 3))
					check("padded", g, padded.CSR(t), at(ref, padded.N, func(v int) graph.NodeID { return place[v] }))
					check("symmetric", g, g.CSR(t).BuildSymmetric(), k.reference(g.Symmetric()))

					h := k.draw(env, oracle.DomainTies, 4, 9)
					check("disjoint union", g, g.Union(h).CSR(t), slices.Concat(ref, k.reference(h)))

					if !k.weighted {
						continue
					}
					scale := math.Ldexp(1, testfw.IntBetween(r, -8, 8))
					scaled := g.MapWeights(func(a oracle.Arc[float64]) float64 { return a.W * scale })
					got, err := k.serial(scaled.CSR(t))
					must(t, "scaled weights", g, err)
					must(t, "scaled weights", g, oracle.Identical(base, got))
					unit := g.MapWeights(func(oracle.Arc[float64]) float64 { return 1 })
					check("unit weights against the unweighted reference", g, unit.CSR(t), oracle.Betweenness(g))
					compared++
				}
			}
			t.Logf("%d comparisons, %d with a positive score", compared, positive)
			if positive < compared/3 {
				t.Errorf("only %d of %d comparisons had a positive score", positive, compared)
			}
		})
	}
	t.Run("unsigned weights", func(t *testing.T) {
		g := oracle.Generate[uint8](r, oracle.DomainUnsigned, oracle.Spec{N: 10})
		must(t, "uint8", g, judge(oracle.Betweenness(g), centrality.Betweenness(g.CSR(t))))
	})
}

// TestVariants duels the serial algorithm with its context and parallel forms on
// small graphs of the domains that shape the work of a sweep, and on one graph
// of 1000 ids.
func TestVariants(t *testing.T) {
	env := testfw.Begin(t)
	for _, k := range kernels() {
		t.Run(k.name, func(t *testing.T) {
			graphs := []*oracle.Graph[float64]{
				k.draw(env, oracle.DomainEmpty, 0, 0),
				k.draw(env, oracle.DomainSingle, 1, 1),
				k.draw(env, oracle.DomainGhost, 8, 20),
				k.draw(env, oracle.DomainTies, 12, 24),
				k.draw(env, oracle.DomainPar, 8, 16),
				k.draw(env, oracle.DomainDisc, 10, 30),
				k.draw(env, oracle.DomainBigID, 4, 4),
				k.draw(env, oracle.DomainCyc, 1000, 1000),
			}
			for _, g := range graphs {
				t.Run(string(g.Domain), func(t *testing.T) {
					c := g.CSR(t)
					base := oracle.Variant[[]float64]{Name: "serial", Run: func(context.Context) ([]float64, error) { return k.serial(c) }}
					oracle.Duel(
						t, base,
						oracle.Variant[[]float64]{Name: "ctx", Run: func(ctx context.Context) ([]float64, error) { return k.ctx(ctx, c) }},
						// The godoc allows a difference only for more than one worker.
						oracle.Variant[[]float64]{Name: "one worker", Run: func(context.Context) ([]float64, error) { return k.parallel(c, 1) }},
						oracle.Variant[[]float64]{Name: "one worker, ctx", Run: func(ctx context.Context) ([]float64, error) { return k.parallelCtx(ctx, c, 1) }},
					)
					oracle.DuelParallel(t, base, g.LiveCount(), func(workers int) ([]float64, error) { return k.parallel(c, workers) },
						func(a, b []float64) error { return oracle.WithinRel(a, b, oracle.BrandesParallelTol(g.N)) })
				})
			}
		})
	}
}

// TestConcurrentCalls runs the algorithms from several goroutines on one shared
// CSR.
func TestConcurrentCalls(t *testing.T) {
	env := testfw.Begin(t)
	for _, k := range kernels() {
		c := k.draw(env, oracle.DomainCyc, 60, 60).CSR(t)
		want, err := k.serial(c)
		must(t, k.name, c, err)
		concurrently(t, k.name, want, func() ([]float64, error) { return k.serial(c) })
		want, err = k.parallel(c, 2)
		must(t, k.name, c, err)
		concurrently(t, k.name+" parallel", want, func() ([]float64, error) { return k.parallel(c, 2) })
	}
}

// TestStore duels the store entry points with the CSR ones on each projection of
// a paged store, and checks their error contract.
func TestStore(t *testing.T) {
	env := testfw.Begin(t)
	for _, k := range kernels() {
		for _, d := range []oracle.Domain{oracle.DomainGhost, oracle.DomainPar} {
			t.Run(k.name+"/"+string(d), func(t *testing.T) {
				ls := oracle.LoadStore(t, env, k.draw(env, d, 8, 14))
				const workers = 3
				for _, proj := range []search.Projection{search.ProjectOutgoing, search.ProjectIncoming, search.ProjectUndirected} {
					oracle.DuelStore(t, ls, proj, k.ctx,
						func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) ([]float64, error) {
							return k.store(ctx, src, f, proj, b)
						})
					oracle.DuelStore(t, ls, proj,
						func(ctx context.Context, c *csr.CSR[float64]) ([]float64, error) {
							return k.parallelCtx(ctx, c, workers)
						},
						func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) ([]float64, error) {
							return k.parallelStore(ctx, src, f, proj, b, workers)
						})
				}
				if d != oracle.DomainPar {
					return
				}
				storeErrors(t, ls, k.name+" store", k.store)
				storeErrors(t, ls, k.name+" parallel store",
					func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection, b *memtrack.Account) ([]float64, error) {
						return k.parallelStore(ctx, src, f, p, b, workers)
					})
			})
		}
	}
	t.Run("zero weight", func(t *testing.T) {
		ls := oracle.LoadStore(t, env, oracle.Generate[float64](env.Rand(), oracle.DomainZeroW, oracle.Spec{N: 5}))
		for _, k := range kernels() {
			if !k.weighted {
				continue
			}
			(&oracle.Errors{Name: "store", Refused: []oracle.Refusal{
				{Name: "serial", Want: centrality.ErrNonPositiveWeight, Run: func() error {
					_, err := k.store(t.Context(), ls.CSRSource(nil), storecsr.Filter{}, search.ProjectOutgoing, oracle.NewAccount(t, 0))
					return err
				}},
				{Name: "parallel", Want: centrality.ErrNonPositiveWeight, Run: func() error {
					_, err := k.parallelStore(t.Context(), ls.CSRSource(nil), storecsr.Filter{}, search.ProjectOutgoing, oracle.NewAccount(t, 0), 2)
					return err
				}},
			}}).Check(t)
		}
	})
}

func storeErrors(t *testing.T, ls *oracle.LoadedStore[float64], name string,
	run func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection, b *memtrack.Account) ([]float64, error),
) {
	t.Helper()
	call := func(ctx context.Context, revoked func() bool, p search.Projection, b *memtrack.Account) error {
		out, err := run(ctx, ls.CSRSource(revoked), storecsr.Filter{}, p, b)
		if err != nil && out != nil {
			t.Errorf("%s returns scores with the error %v", name, err)
		}
		return err
	}
	(&oracle.Errors{
		Name: name,
		Ctx: func(ctx context.Context) error {
			return call(ctx, nil, search.ProjectOutgoing, oracle.NewAccount(t, 0))
		},
		Budget: func(ctx context.Context, b *memtrack.Account) error { return call(ctx, nil, search.ProjectOutgoing, b) },
		Projection: func(ctx context.Context, p search.Projection) error {
			return call(ctx, nil, p, oracle.NewAccount(t, 0))
		},
		Revoked: func(ctx context.Context) error {
			return call(ctx, func() bool { return true }, search.ProjectOutgoing, oracle.NewAccount(t, 0))
		},
	}).Check(t)
}

// TestGoldens compares every entry point with networkx. The goldens hold simple
// graphs only: networkx does not count parallel arcs as distinct paths.
func TestGoldens(t *testing.T) {
	testfw.Begin(t)
	for _, k := range kernels() {
		family := "betweenness"
		if k.weighted {
			family = "betweenness_weighted"
		}
		t.Run(family, func(t *testing.T) {
			compared, positive := 0, 0
			for _, f := range golden.LoadFamily(t, family) {
				g := f.Graph(t)
				c := g.CSR(t)
				undirected := f.Values.Floats(t, "undirected")
				for i := range undirected {
					undirected[i] *= golden.UndirectedFactor
				}
				for _, v := range []struct {
					name string
					c    *csr.CSR[float64]
					want []float64
				}{{"directed", c, f.Values.Floats(t, "directed")}, {"undirected", c.BuildSymmetric(), undirected}} {
					got, err := k.serial(v.c)
					must(t, f.ID()+" "+v.name, g, err)
					want := make([]*big.Rat, len(v.want))
					for i, x := range v.want {
						want[i] = new(big.Rat).SetFloat64(x)
					}
					must(t, f.ID()+" "+v.name, g, oracle.WithinRat(want, got, ratTol))
					compared++
					if slices.Max(v.want) > 0 {
						positive++
					}
				}
			}
			t.Logf("%d comparisons, %d with a positive score", compared, positive)
			if compared < 40 || positive < 20 {
				t.Errorf("%d comparisons, %d with a positive score: too few", compared, positive)
			}
		})
	}
}

// TestErrors checks the cancellation contract of every context form and the
// weights the weighted algorithm refuses.
func TestErrors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, k := range kernels() {
		t.Run(k.name, func(t *testing.T) {
			g := k.draw(env, oracle.DomainCyc, 40, 40)
			c := g.CSR(t)
			(&oracle.Errors{Name: "ctx", Ctx: func(ctx context.Context) error {
				_, err := k.ctx(ctx, c)
				return err
			}}).Check(t)
			(&oracle.Errors{Name: "parallel ctx", Ctx: func(ctx context.Context) error {
				_, err := k.parallelCtx(ctx, c, 3)
				return err
			}}).Check(t)
			// One poll per source vertex.
			perSource := oracle.GranularityOf(map[bool]string{false: "brandes", true: "weighted-brandes"}[k.weighted])
			oracle.CheckPolls(t, g.N/perSource.Steps, func(ctx context.Context) error {
				out, err := k.ctx(ctx, c)
				if err != nil && out != nil {
					t.Errorf("scores returned with the error %v", err)
				}
				return err
			})
			if !k.weighted {
				return
			}
			var refused []oracle.Refusal
			for _, bad := range []struct {
				name string
				w    float64
				want error
			}{
				{"NaN", math.NaN(), centrality.ErrInvalidInput},
				{"+Inf", math.Inf(1), centrality.ErrInvalidInput},
				{"-Inf", math.Inf(-1), centrality.ErrInvalidInput},
				{"zero", 0, centrality.ErrNonPositiveWeight},
				{"negative zero", math.Copysign(0, -1), centrality.ErrNonPositiveWeight},
				{"negative", -0.5, centrality.ErrNonPositiveWeight},
			} {
				h := g.Clone()
				h.Arcs[r.IntN(len(h.Arcs))].W = bad.w
				hc := h.CSR(t)
				refused = append(refused,
					oracle.Refusal{Name: bad.name, Want: bad.want, Run: func() error { _, err := k.serial(hc); return err }},
					oracle.Refusal{Name: bad.name + ", parallel", Want: bad.want, Run: func() error { _, err := k.parallel(hc, 2); return err }},
				)
			}
			(&oracle.Errors{Name: "weights", Refused: refused}).Check(t)
		})
	}
}

// TestDetectsNormalisation proves the reference and the certificate reject an
// entry point that normalises its scores by (n−1)(n−2).
func TestDetectsNormalisation(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, k := range kernels() {
		rejected := 0
		for range testfw.AtLeast(r, 5) {
			g := k.draw(env, oracle.DomainSparse, 6, 12) // a tree: some id lies between two others
			got, err := k.serial(g.CSR(t).BuildSymmetric())
			must(t, k.name, g, err)
			for i := range got {
				got[i] /= float64((g.N - 1) * (g.N - 2))
			}
			s := g.Symmetric()
			if judge(k.reference(s), got) == nil {
				t.Errorf("%s: normalised scores accepted by the reference\n%s", k.name, g)
			}
			if !k.weighted && oracle.CheckBetweenness(s, got) == nil {
				t.Errorf("normalised scores accepted by the certificate\n%s", g)
			}
			rejected++
		}
		if rejected == 0 {
			t.Errorf("%s: no input", k.name)
		}
	}
}

// doubledPath is the directed path of n ids with every arc doubled: 2^(n−1)
// shortest paths join its ends, and id i scores i·(n−1−i) exactly.
func doubledPath(n int) (g *oracle.Graph[float64], want []*big.Rat) {
	g = &oracle.Graph[float64]{N: n}
	for i := range n {
		want = append(want, big.NewRat(int64(i)*int64(n-1-i), 1))
		if i+1 < n {
			a := oracle.Arc[float64]{From: graph.NodeID(i), To: graph.NodeID(i + 1), W: 1}
			g.Arcs = append(g.Arcs, a, a)
		}
	}
	return g, want
}

// layered is the directed graph of layers of width ids with every arc between
// consecutive layers: width^(d−1) shortest paths join two ids d ≥ 1 layers apart.
// By symmetry an id of layer i carries 1/width of the paths of each of the
// width² pairs of an earlier and a later layer: i·(layers−1−i)·width in all.
func layered(layers, width int) (g *oracle.Graph[float64], want []*big.Rat) {
	g = &oracle.Graph[float64]{N: layers * width}
	for i := range layers {
		for u := range width {
			want = append(want, big.NewRat(int64(i*(layers-1-i)*width), 1))
			for v := 0; v < width && i+1 < layers; v++ {
				g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: graph.NodeID(i*width + u), To: graph.NodeID((i+1)*width + v), W: 1})
			}
		}
	}
	return g, want
}

// twoRoutes joins id 0 to the last id by two routes of length arcs, one with
// every arc doubled: 2^length paths against 1. Ids 1 to length−1 lie on the
// doubled route, the next length−1 on the single one. The share 1/(2^length+1)
// that the end pair gives the single route is below 1e-300 and left out.
func twoRoutes(length int) (g *oracle.Graph[float64], want []*big.Rat) {
	last := 2*length - 1
	g = &oracle.Graph[float64]{N: last + 1}
	want = append(want, new(big.Rat))
	for _, route := range []struct{ first, copies, endPair int }{{1, 2, 1}, {length, 1, 0}} {
		prev := 0
		for i := 1; i <= length; i++ {
			next := route.first + i - 1
			if i == length {
				next = last
			} else {
				want = append(want, big.NewRat(int64(i*(length-i)-1+route.endPair), 1))
			}
			for range route.copies {
				g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: graph.NodeID(prev), To: graph.NodeID(next), W: 1})
			}
			prev = next
		}
	}
	return g, append(want, new(big.Rat))
}

// TestManyShortestPaths checks the scores when the number of shortest paths is
// at, just beyond and far beyond the largest float64 (rmp #3799), where the
// counts of one graph range from 1 to more than 2^1024.
func TestManyShortestPaths(t *testing.T) {
	testfw.Begin(t)
	for _, input := range []struct {
		name  string
		build func() (*oracle.Graph[float64], []*big.Rat)
	}{
		{"doubled path, largest count 2^1023", func() (*oracle.Graph[float64], []*big.Rat) { return doubledPath(1024) }},
		{"doubled path, one count of 2^1024", func() (*oracle.Graph[float64], []*big.Rat) { return doubledPath(1025) }},
		{"doubled path, counts up to 2^1025", func() (*oracle.Graph[float64], []*big.Rat) { return doubledPath(1026) }},
		{"layers of three, counts up to 3^658", func() (*oracle.Graph[float64], []*big.Rat) { return layered(660, 3) }},
		{"doubled and single route", func() (*oracle.Graph[float64], []*big.Rat) { return twoRoutes(1100) }},
	} {
		t.Run(input.name, func(t *testing.T) {
			g, want := input.build()
			c := g.CSR(t)
			for _, k := range kernels() {
				serial, err := k.serial(c)
				if err == nil {
					err = oracle.WithinRat(want, serial, ratTol)
				}
				if err != nil {
					t.Errorf("%s: %v", k.name, err)
				}
				parallel, err := k.parallel(c, 4)
				if err == nil {
					err = oracle.WithinRat(want, parallel, ratTol)
				}
				if err != nil {
					t.Errorf("%s, parallel: %v", k.name, err)
				}
			}
		})
	}
}

// form is one entry point of a kernel, bound to a graph.
type form struct {
	name string
	run  func() ([]float64, error)
}

// forms returns the six entry points of k over c and src, a store with the same
// graph.
func (k *kernel) forms(t *testing.T, c *csr.CSR[float64], src storecsr.Source[float64]) []form {
	t.Helper()
	const workers = 2
	return []form{
		{"serial", func() ([]float64, error) { return k.serial(c) }},
		{"ctx", func() ([]float64, error) { return k.ctx(t.Context(), c) }},
		{"parallel", func() ([]float64, error) { return k.parallel(c, workers) }},
		{"parallel ctx", func() ([]float64, error) { return k.parallelCtx(t.Context(), c, workers) }},
		{"store", func() ([]float64, error) {
			return k.store(t.Context(), src, storecsr.Filter{}, search.ProjectOutgoing, oracle.NewAccount(t, 0))
		}},
		{"parallel store", func() ([]float64, error) {
			return k.parallelStore(t.Context(), src, storecsr.Filter{}, search.ProjectOutgoing, oracle.NewAccount(t, 0), workers)
		}},
	}
}

// weightedKernel returns the weighted algorithm.
func weightedKernel() kernel { return kernels()[1] }

// TestWeightlessCSR checks every weighted form on a graph without weights, which
// csr.FromArrays defines as all-zero weights: it must be refused (rmp #3798).
func TestWeightlessCSR(t *testing.T) {
	env := testfw.Begin(t)
	c := csr.FromArrays[float64]([]uint64{0, 1, 2, 2}, []graph.NodeID{1, 2}, nil, 3, 2)
	must(t, "Validate", c, c.Validate())
	src := oracle.LoadStore(t, env, oracle.FromCSR(c)).CSRSource(nil)
	src.Decode = nil // projects a CSR without weights
	arcless := csr.FromArrays[float64]([]uint64{0, 0, 0}, nil, nil, 2, 0)
	for _, k := range kernels() {
		for _, f := range k.forms(t, c, src) {
			got, err := f.run()
			if k.weighted {
				if !errors.Is(err, centrality.ErrNonPositiveWeight) || got != nil {
					t.Errorf("%s, %s: %v, %v; want ErrNonPositiveWeight", k.name, f.name, got, err)
				}
			} else if err != nil {
				t.Errorf("%s, %s: %v", k.name, f.name, err)
			}
		}
		got, err := k.serial(arcless)
		must(t, k.name+" without arcs", arcless, err)
		must(t, k.name+" without arcs", arcless, oracle.Identical(make([]float64, 2), got))
	}
}

// TestWeightsBeyondRounding checks every weighted form on weights that a float64
// distance cannot add up: one lost to rounding (rmp #3815) and sums above the
// largest float64 (rmp #3816).
func TestWeightsBeyondRounding(t *testing.T) {
	env := testfw.Begin(t)
	const smallest = math.SmallestNonzeroFloat64
	arc := func(from, to graph.NodeID, w float64) oracle.Arc[float64] {
		return oracle.Arc[float64]{From: from, To: to, W: w}
	}
	k := weightedKernel()
	for _, tc := range []struct {
		name string
		n    int
		arcs []oracle.Arc[float64]
		want []int64
	}{
		{"absorbed weight", 3, []oracle.Arc[float64]{arc(0, 1, 1), arc(1, 0, 1), arc(1, 2, 1e-20), arc(2, 1, 1e-20)}, []int64{0, 2, 0}},
		// From 0, the self-loop ties with the distance of its own node.
		{"absorbed self-loop", 3, []oracle.Arc[float64]{arc(0, 1, 1), arc(1, 1, 1e-20), arc(1, 2, 1)}, []int64{0, 1, 0}},
		{"path of 2e308", 3, []oracle.Arc[float64]{arc(0, 1, 1e308), arc(1, 2, 1e308)}, []int64{0, 1, 0}},
		// Both routes from 0 to 3 are too long; the one over 2 is shorter.
		{"two paths above 1.8e308", 4, []oracle.Arc[float64]{
			arc(0, 1, 1.5e308), arc(1, 3, 1.5e308), arc(0, 2, 1.2e308), arc(2, 3, 1.2e308),
		}, []int64{0, 0, 1, 0}},
		// The route 0-1-2 of two smallest floats beats the arc of three, also
		// for the targets whose distance needs a larger unit.
		{"smallest and largest", 5, []oracle.Arc[float64]{
			arc(0, 1, smallest), arc(1, 2, smallest), arc(0, 2, 3*smallest), arc(2, 3, 1e308), arc(3, 4, 1e308),
		}, []int64{0, 3, 4, 3, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &oracle.Graph[float64]{N: tc.n, Arcs: tc.arcs}
			ls := oracle.LoadStore(t, env, g)
			for _, f := range k.forms(t, g.CSR(t), ls.CSRSource(nil)) {
				got, err := f.run()
				must(t, f.name, g, err)
				if strings.HasSuffix(f.name, "store") { // indexed by store id
					scores := make([]float64, tc.n)
					for v := range scores {
						scores[v] = got[ls.ID[v]]
					}
					got = scores
				}
				for v, want := range tc.want {
					if got[v] != float64(want) {
						t.Errorf("%s: scores %v, want %v", f.name, got, tc.want)
						break
					}
				}
			}
		})
	}
}

// TestExtremeWeights compares the weighted algorithm with references that do not
// depend on the size of the weights.
//
//   - Scaled: a power of two that lifts the largest weight to at least 2^1023
//     changes no comparison of path lengths, so the exact reference of the
//     original weights holds although most paths exceed the largest float64.
//   - Trees: the only path between two ids is the shortest whatever the weights,
//     so weights drawn over the whole range of float64 give the unweighted score.
func TestExtremeWeights(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	k := weightedKernel()
	tooLong, compared := 0, 0
	for _, d := range k.domains {
		for range testfw.AtLeast(r, 5) {
			// Weights of 4 to 7 eighths of 2^1024 once scaled: they tie, and
			// every path of two arcs is too long.
			g := k.draw(env, d, 4, 12).MapWeights(func(oracle.Arc[float64]) float64 { return float64(testfw.IntBetween(r, 4, 7)) })
			ref := k.reference(g)
			high := 0.0
			for _, a := range g.Arcs {
				high = max(high, a.W)
			}
			_, exp := math.Frexp(high)
			scaled := g.MapWeights(func(a oracle.Arc[float64]) float64 { return math.Ldexp(a.W, 1024-exp) })
			got, err := k.serial(scaled.CSR(t))
			must(t, "scaled", scaled, err)
			must(t, "scaled", scaled, judge(ref, got))
			compared++
			if m, ok := oracle.FloydWarshall(g); ok {
				for i, far := range m.Dist {
					if m.Found[i] && math.IsInf(math.Ldexp(far, 1024-exp), 0) {
						tooLong++
						break
					}
				}
			}

			tree := k.draw(env, oracle.DomainSparse, 4, 14)
			ref = oracle.Betweenness(tree.Symmetric())
			wild := tree.MapWeights(func(oracle.Arc[float64]) float64 {
				return math.Ldexp(1+r.Float64(), testfw.IntBetween(r, -1070, 1023))
			})
			c := wild.CSR(t).BuildSymmetric()
			got, err = k.serial(c)
			must(t, "tree", wild, err)
			must(t, "tree", wild, judge(ref, got))
			got, err = k.parallel(c, 3)
			must(t, "tree, parallel", wild, err)
			must(t, "tree, parallel", wild, judge(ref, got))
			compared += 2
		}
	}
	t.Logf("%d comparisons, %d graphs with a distance above the largest float64", compared, tooLong)
	if compared < 200 || tooLong < 20 {
		t.Errorf("%d comparisons, %d graphs with a distance above the largest float64: too few", compared, tooLong)
	}
}
