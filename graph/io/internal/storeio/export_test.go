package storeio_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// exporter is one store writer and the in-memory writer whose record bytes
// it must reproduce.
type exporter struct {
	name  string
	mem   func(io.Writer, *lpg.Graph[string, int64]) error
	store func(context.Context, io.Writer, *storeio.Graph) error
}

func csvExporter(name string, opts csv.Options) exporter {
	return exporter{
		name: name,
		mem: func(w io.Writer, g *lpg.Graph[string, int64]) error {
			_, err := csv.Write(w, g.AdjList(), opts)
			return err
		},
		store: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := csv.WriteStoreCtx(ctx, w, g, opts)
			return err
		},
	}
}

var exporters = []exporter{
	csvExporter("csv", csv.DefaultOptions()),
	csvExporter("csv-header-sanitised", csv.Options{HasHeader: true, SanitizeFormulae: true}),
	csvExporter("csv-semicolon", csv.Options{Delimiter: ';', Comment: '='}),
	{
		name:  "dot",
		mem:   func(w io.Writer, g *lpg.Graph[string, int64]) error { return dot.Write(w, g.AdjList()) },
		store: dot.WriteStoreCtx,
	},
	{
		name:  "graphml",
		mem:   func(w io.Writer, g *lpg.Graph[string, int64]) error { return graphml.Write(w, g.AdjList()) },
		store: graphml.WriteStoreCtx,
	},
	{
		name:  "graphml-props",
		mem:   graphml.WriteWithProps,
		store: graphml.WriteStoreWithPropsCtx,
	},
	{
		name: "jsonl",
		mem: func(w io.Writer, g *lpg.Graph[string, int64]) error {
			_, err := jsonl.Write(w, g.AdjList())
			return err
		},
		store: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := jsonl.WriteStoreCtx(ctx, w, g)
			return err
		},
	},
	{
		name: "jsonl-props",
		mem: func(w io.Writer, g *lpg.Graph[string, int64]) error {
			_, err := jsonl.WriteWithProps(w, g)
			return err
		},
		store: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := jsonl.WriteStoreWithPropsCtx(ctx, w, g)
			return err
		},
	},
}

// compareExports runs every exporter on the store and on the in-memory graph
// built in the store's export order, and requires identical bytes.
func compareExports(t *testing.T, g *storeio.Graph, mem *lpg.Graph[string, int64]) {
	t.Helper()
	for _, ex := range exporters {
		var want, got bytes.Buffer
		if err := ex.mem(&want, mem); err != nil {
			t.Fatalf("%s: in-memory writer: %v", ex.name, err)
		}
		if err := ex.store(context.Background(), &got, g); err != nil {
			t.Fatalf("%s: store writer: %v", ex.name, err)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Errorf("%s: store export differs from the in-memory export\n--- store ---\n%s\n--- in-memory ---\n%s", ex.name, got.Bytes(), want.Bytes())
		}
	}
}

// TestWriteStore_MatchesInMemoryWriters proves, for every weight encoding
// (varint codec, fixed width with and without the adjacency copy, a 4-byte
// fixed width, weightless) and every writer, that the store export is byte
// for byte the in-memory export of the same graph inserted in the documented
// store order — node id, then (target id, relationship id) — on a graph whose
// keys share one in-memory Mapper shard, where the in-memory writer's order
// is its insertion order (see sameShard).
func TestWriteStore_MatchesInMemoryWriters(t *testing.T) {
	t.Parallel()
	for _, m := range weightModes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			g := openMem(t, m, nil)
			f := sameShard(t, standardFixture())
			l := load(t, g, m, f)
			compareExports(t, g, l.memGraph(t, f))
		})
	}
}

// TestWriteStore_RandomGraphsMatchInMemoryWriters is the property form of
// the byte comparison: random graphs — random insertion order across several
// transactions, parallel relationships, self-loops, isolated nodes, random
// weights — export identically through the store and in-memory writers.
func TestWriteStore_RandomGraphsMatchInMemoryWriters(t *testing.T) {
	t.Parallel()
	for seed := range uint64(6) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 3491)) //nolint:gosec // G404: seeded PCG — the test needs a reproducible graph per seed, which a CSPRNG would destroy.
			m := weightModes[int(seed)%len(weightModes)]
			g := openMem(t, m, nil)
			var all fixture
			// Several transactions so ids, relationship chains and dense
			// conversions are not one transaction's layout.
			parts := make([]fixture, 0, 3)
			for range 3 {
				f := randomFixture(rng, 14, 40)
				parts = append(parts, f)
				all.nodes = append(all.nodes, f.nodes...)
				all.edges = append(all.edges, f.edges...)
			}
			// Rename every key once, over the whole graph, then load the
			// parts with the renamed keys.
			named := sameShard(t, all)
			nodes, edges := named.nodes, named.edges
			for _, f := range parts {
				part := fixture{nodes: nodes[:len(f.nodes)], edges: edges[:len(f.edges)]}
				nodes, edges = nodes[len(f.nodes):], edges[len(f.edges):]
				load(t, g, m, part)
			}
			all = named
			// Rebuild the expectation from what the store holds: ids from
			// the user keys, relationships from a traversal (whose order
			// the expectation re-sorts, so it does not assume it).
			all = sameShard(t, merge(all))
			l := reload(t, g, m, all)
			compareExports(t, g, l.memGraph(t, all))
		})
	}
}

// randomFixture draws nodes with random labels and properties and edges
// between them, with self-loops and parallel relationships.
func randomFixture(rng *rand.Rand, nodes, edges int) fixture {
	var f fixture
	for range nodes {
		n := node{key: fmt.Sprintf("k%d", rng.IntN(3*nodes))}
		if rng.IntN(2) == 0 {
			n.labels = append(n.labels, fmt.Sprintf("L%d", rng.IntN(4)))
		}
		if rng.IntN(2) == 0 {
			n.props = append(n.props, storeio.Prop{Key: fmt.Sprintf("p%d", rng.IntN(3)), Value: lpg.Int64Value(rng.Int64N(100))})
		}
		f.nodes = append(f.nodes, n)
	}
	for range edges {
		s := f.nodes[rng.IntN(len(f.nodes))].key
		d := f.nodes[rng.IntN(len(f.nodes))].key
		f.edges = append(f.edges, edge{src: s, dst: d, w: rng.Int64() - rng.Int64()})
	}
	return f
}

// reload returns the loaded description of everything g holds for the keys
// of f: ids from the store, relationships from a traversal of each node at
// the newest snapshot, in the documented export order.
func reload(t *testing.T, g *storeio.Graph, m weightMode, f fixture) loaded {
	t.Helper()
	ctx := context.Background()
	l := loaded{keyOf: map[uint64]string{}, ids: map[string]uint64{}}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("Rollback: %v", err)
		}
	}()
	for _, n := range f.nodes {
		id, ok, err := tx.NodeID(ctx, n.key)
		if err != nil || !ok {
			t.Fatalf("NodeID(%q) = %v, %v", n.key, ok, err)
		}
		l.keyOf[id], l.ids[n.key] = n.key, id
	}
	trav := g.Kernel().RelTraversalCursor()
	defer trav.Close()
	rc := g.Kernel().RelCursor()
	defer rc.Close()
	for id := range l.keyOf {
		l.order = append(l.order, id)
	}
	slices.Sort(l.order)
	for _, id := range l.order {
		trav.Init(ctx, tx.Snapshot(), id, record.Outgoing, nil)
		for trav.Next() {
			var w int64
			if m.codec != nil {
				found, err := rc.Single(ctx, tx.Snapshot(), trav.RelID())
				if err != nil || !found {
					t.Fatalf("RelCursor.Single(%d) = %v, %v", trav.RelID(), found, err)
				}
				if w, _, err = m.codec.Decode(rc.Weight()); err != nil {
					t.Fatalf("decode weight: %v", err)
				}
			}
			l.rels = append(l.rels, rel{src: id, dst: trav.Target(), id: trav.RelID(), w: w})
		}
		if err := trav.Err(); err != nil {
			t.Fatalf("traversal: %v", err)
		}
	}
	sortRels(l.rels)
	return l
}

// TestWriteStore_UnkeyedNode proves the fail-closed rule: a node without a
// user key (paged.Tx.CreateNode) stops every writer with ErrUnkeyedNode,
// whether it is reached by the node scan or only as a relationship target.
func TestWriteStore_UnkeyedNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, asTarget := range []bool{false, true} {
		t.Run(fmt.Sprintf("asTarget=%v", asTarget), func(t *testing.T) {
			t.Parallel()
			g := openMem(t, varintMode, nil)
			err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				// The keyed source gets the lower id, so the edge pass
				// reaches the unkeyed target through OutRels before the
				// node scan reaches it.
				src, _, err := tx.MergeNode(ctx, "src")
				if err != nil {
					return err
				}
				id, err := tx.CreateNode(ctx, []string{"Anon"}, nil)
				if err != nil {
					return err
				}
				if asTarget {
					_, err = tx.CreateRel(ctx, src, id, paged.DefaultRelType, 1, nil)
				}
				return err
			})
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			for _, ex := range exporters {
				err := ex.store(ctx, io.Discard, g)
				if !errors.Is(err, storeio.ErrUnkeyedNode) {
					t.Errorf("%s: err = %v, want ErrUnkeyedNode", ex.name, err)
				}
			}
			for name, sentinel := range map[string]error{"csv": csv.ErrUnkeyedNode, "dot": dot.ErrUnkeyedNode, "graphml": graphml.ErrUnkeyedNode, "jsonl": jsonl.ErrUnkeyedNode} {
				if !errors.Is(sentinel, storeio.ErrUnkeyedNode) {
					t.Errorf("%s.ErrUnkeyedNode is not storeio.ErrUnkeyedNode", name)
				}
			}
		})
	}
}

// TestWriteStore_ContextAndNil proves the entry guards: a cancelled context
// returns its error before anything is written, and a nil store is refused.
func TestWriteStore_ContextAndNil(t *testing.T) {
	t.Parallel()
	g := openMem(t, varintMode, nil)
	load(t, g, varintMode, standardFixture())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, ex := range exporters {
		var b bytes.Buffer
		if err := ex.store(ctx, &b, g); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: cancelled export err = %v, want context.Canceled", ex.name, err)
		}
		if b.Len() != 0 {
			t.Errorf("%s: cancelled export wrote %d bytes", ex.name, b.Len())
		}
		if err := ex.store(context.Background(), io.Discard, nil); !errors.Is(err, storeio.ErrNilGraph) {
			t.Errorf("%s: nil store err = %v, want ErrNilGraph", ex.name, err)
		}
	}
}
