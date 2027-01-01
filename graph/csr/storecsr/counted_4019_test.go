package storecsr_test

// A build sized by the relationship counters makes one pass and gives what the two passes
// give, whatever the counters say (rmp #4019).

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// graph4019 is the model of a store: its nodes and its relationships.
type graph4019 struct {
	nodes []uint64
	arcs  []arc
}

func (g graph4019) want(types []string, weights bool) expected {
	return project(g.nodes, g.arcs, int64(slices.Max(g.nodes)), keepAll,
		typeFor(filterCase{types: types}), weights)
}

// change4019 makes a few changes in one transaction and returns the model after them. Every node
// has the label Even, so that a filter on it selects all of them in two passes. inside runs before
// the commit.
func change4019(t *testing.T, r *rand.Rand, g *paged.Graph[int, int64], key *int, was graph4019, n int, inside func(*paged.Tx[int, int64], graph4019)) graph4019 {
	t.Helper()
	ctx := context.Background()
	var now graph4019
	err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		now = graph4019{nodes: slices.Clone(was.nodes), arcs: slices.Clone(was.arcs)}
		for range n {
			switch {
			case len(now.nodes) < 3 || r.IntN(4) == 0:
				*key++
				id, _, err := tx.CreateKeyedNode(ctx, *key, []string{labelEven}, nil)
				if err != nil {
					return err
				}
				now.nodes = append(now.nodes, id)
			case len(now.arcs) > 0 && r.IntN(5) == 0:
				i := r.IntN(len(now.arcs))
				if err := tx.DeleteRel(ctx, now.arcs[i].rel); err != nil {
					return err
				}
				now.arcs = slices.Delete(now.arcs, i, i+1)
			default:
				a := arc{src: now.nodes[r.IntN(len(now.nodes))/(1+r.IntN(4))], dst: now.nodes[r.IntN(len(now.nodes))], w: r.Int64N(9), typ: typeA}
				if r.IntN(2) == 0 {
					a.typ = typeB
				}
				var err error
				if a.rel, err = tx.CreateRel(ctx, a.src, a.dst, a.typ, a.w, nil); err != nil {
					return err
				}
				now.arcs = append(now.arcs, a)
			}
		}
		tx.NextStatement()
		if inside != nil {
			inside(tx, now)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return now
}

func TestBuildCounted_4019(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, m := range modes[:2] {
		t.Run(m.name, func(t *testing.T) {
			g := openStore[int64](t, m)
			key, now := 0, change4019(t, r, g, new(int), graph4019{}, 0, nil)
			type reader struct {
				src storecsr.Source[int64]
				g   graph4019
			}
			readers := make([]reader, 0, 8)
			exact, declined := 0, 0
			check := func(src storecsr.Source[int64], g4 graph4019) {
				t.Helper()
				for _, types := range [][]string{nil, {typeA}, {typeB, typeA, typeB}, {"Missing"}} {
					var f storecsr.Filter
					if types != nil {
						f.Types = tokenIDs(t, g, true, types...)
					}
					want := g4.want(types, true)
					n, ok, err := storecsr.Counted(t.Context(), src, f, newAccount(t, 0))
					switch {
					case err != nil:
						t.Fatal(err)
					case !ok:
						declined++
					case n != uint64(len(want.edges)):
						t.Fatalf("types %v: the counters say %d of %d arcs", types, n, len(want.edges))
					default:
						exact++
					}
					c := buildOK(t, src, f)
					checkCSR(t, c, &want, idInt64)
					// The same without the counters, and with counters that are wrong.
					n = uint64(len(want.edges))
					for _, say := range []struct {
						n  uint64
						ok bool
					}{{0, false}, {n, true}, {n + 1 + r.Uint64N(9), true}, {n - r.Uint64N(n+1), true}} {
						acct := newAccount(t, 0)
						c, err := storecsr.BuildCounted(t.Context(), src, f, acct, say.n, say.ok)
						if err != nil {
							t.Fatalf("counted %v: %v", say, err)
						}
						checkCSR(t, c, &want, idInt64)
						if held := int64(g.Kernel().NodeIDHighWater()+1)*8 + int64(n)*24; acct.Used() != held {
							t.Fatalf("counted %v: %d bytes charged, the arrays have %d", say, acct.Used(), held)
						}
						c.Release()
						if acct.Used() != 0 {
							t.Fatalf("counted %v: %d bytes stay charged", say, acct.Used())
						}
					}
					f.Labels = tokenIDs(t, g, false, labelEven) // of every node
					two := buildOK(t, src, f)
					checkCSR(t, two, &want, idInt64)
					c.Release()
					two.Release()
				}
			}
			for range 8 {
				now = change4019(t, r, g, &key, now, 5+r.IntN(60), func(tx *paged.Tx[int, int64], g4 graph4019) {
					check(storecsr.Source[int64]{Kernel: g.Kernel(), Snapshot: tx.View().PagedSnapshot(), Decode: int64Decoder()}, g4)
				})
				readers = append(readers, reader{pin(t, g, int64Decoder()), now})
				check(readers[len(readers)-1].src, now)
				old := readers[r.IntN(len(readers))]
				check(old.src, old.g)
			}
			if exact < 20 || declined < 20 {
				t.Errorf("%d answers of the counters, %d refusals: the test shows little", exact, declined)
			}
		})
	}
}

// TestBuildReadsEachNodeOnce_4019: the reads of pages of a build follow the nodes, one read of
// each and not four.
func TestBuildReadsEachNodeOnce_4019(t *testing.T) {
	testfw.Begin(t)
	const nodes, rels = 3000, 12000
	g := openStore[int64](t, modes[0])
	key := 0
	ctx := context.Background()
	err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		ids := make([]uint64, nodes)
		for i := range ids {
			var err error
			key++
			if ids[i], _, err = tx.CreateKeyedNode(ctx, key, nil, nil); err != nil {
				return err
			}
		}
		for i := range rels {
			if _, err := tx.CreateRel(ctx, ids[i%nodes], ids[i*31%nodes], typeA, 1, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	pager := g.Components().Pager
	g.Components().Purger.Drain(ctx) // it reads a page for each version of the load
	src := pin[int64](t, g, nil)     // a weight that is no copy is a read of its relationship
	fewest := ^uint64(0)             // purge and the checkpointer read pages too
	for range 5 {
		before := pager.Stats()
		buildOK(t, src, storecsr.Filter{}).Release()
		after := pager.Stats()
		fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
	}
	t.Logf("%d page reads for %d nodes", fewest, nodes)
	if fewest > 3*nodes { // the slot and the run of its body, and what the race build reads again
		t.Errorf("%d page reads for %d nodes", fewest, nodes)
	}
}

func BenchmarkBuild_4019(b *testing.B) {
	const nodes = 20_000
	ctx := context.Background()
	// A cache that holds the graph.
	g, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 64 << 20})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = g.Close(context.Background()) })
	ids := make([]uint64, nodes)
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for i := range ids {
			var err error
			if ids[i], _, err = tx.CreateKeyedNode(ctx, i, []string{labelEven}, nil); err != nil {
				return err
			}
		}
		for i := range 5 * nodes {
			if _, err := tx.CreateRel(ctx, ids[i%nodes], ids[i*7919%nodes], typeA, int64(i), nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	src := pin[int64](b, g, nil) // topology: a weight that is no copy is a read of its relationship
	for _, c := range []struct {
		name string
		f    storecsr.Filter
	}{{"All", storecsr.Filter{}}, {"OfLabel", storecsr.Filter{Labels: tokenIDs(b, g, false, labelEven)}}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				buildOK(b, src, c.f).Release()
			}
		})
	}
}
