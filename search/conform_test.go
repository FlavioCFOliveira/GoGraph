package search_test

import (
	"cmp"
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/sourceconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// conformNodes is the base node count of the conformance graphs (scaled by
// testfw.AtLeast): enough for self-loops, parallel arcs and several types.
const conformNodes = 24

// conformGraph draws the random graph data (F11) both sources serve.
func conformGraph(env *testfw.Env) *randgen.GraphData {
	r := env.Rand()
	return randgen.Graph(r, randgen.GraphSpec{
		Nodes: testfw.AtLeast(r, conformNodes), AvgDegree: 3, Labels: 1, RelTypes: 3, PropKeys: 1,
		SelfLoopProb: 0.1, ParallelProb: 0.15, HubSkew: 0.3, MinWeight: -50, MaxWeight: 50,
	})
}

// TestSourceConformanceCSR runs the sourceconf suite over CSRSource on CSRs
// built from random graph data: arcs in forward- and reverse-CSR order (the
// order of the input within each node), Has the id range [0, n).
func TestSourceConformanceCSR(t *testing.T) {
	testfw.Begin(t)
	sourceconf.Run(t, func(t *testing.T, env *testfw.Env) *sourceconf.Fixture[int64] {
		d := conformGraph(env)
		n := len(d.Nodes)
		f := &sourceconf.Fixture[int64]{Out: map[graph.NodeID][]search.Arc[int64]{}, In: map[graph.NodeID][]search.Arc[int64]{}}
		for i := range n {
			f.Nodes = append(f.Nodes, graph.NodeID(i))
		}
		f.Absent = []graph.NodeID{graph.NodeID(n), graph.NodeID(n + 5)}
		for _, rel := range d.Rels {
			src, dst := graph.NodeID(rel.Src), graph.NodeID(rel.Dst)
			f.Out[src] = append(f.Out[src], search.Arc[int64]{To: dst, Weight: rel.Weight})
			f.In[dst] = append(f.In[dst], search.Arc[int64]{To: src, Weight: rel.Weight})
		}
		f.Source = search.NewCSRSource(conformCSR(n, f.Out), conformCSR(n, f.In))
		return f
	}, sourceconf.Caps{})
}

// conformCSR lays arcs out as a CSR over ids [0, n), each node's run in the
// order of arcs[node].
func conformCSR(n int, arcs map[graph.NodeID][]search.Arc[int64]) *csr.CSR[int64] {
	vertices := make([]uint64, n+1)
	var edges []graph.NodeID
	var weights []int64
	for i := range n {
		for _, a := range arcs[graph.NodeID(i)] {
			edges = append(edges, a.To)
			weights = append(weights, a.Weight)
		}
		vertices[i+1] = uint64(len(edges))
	}
	return csr.FromArrays(vertices, edges, weights, uint64(n), uint64(len(edges)))
}

// TestSourceConformanceCursor runs the sourceconf suite over CursorSource on
// a storetest store holding the same random graph data: arcs in the kernel
// order (type, OUT then LOOP for Out, LOOP then IN for In, neighbour,
// relationship id), Has the presence at the snapshot, cancellation through
// ctx and revocation through CursorConfig.Revoked.
func TestSourceConformanceCursor(t *testing.T) {
	testfw.Begin(t)
	sourceconf.Run(t, newCursorFixture, sourceconf.Caps{Cancel: true, Revoke: true})
}

// newCursorFixture loads random graph data into a storetest store and returns
// a CursorSource over a pinned snapshot with the model of its arcs.
func newCursorFixture(t *testing.T, env *testfw.Env) *sourceconf.Fixture[int64] {
	d := conformGraph(env)
	s := storetest.Open[string, int64](t, env)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.Close(ctx); err != nil {
			t.Errorf("store close: %v", err)
		}
	})
	g := s.Graph()
	ctx := t.Context()
	ids := make([]uint64, len(d.Nodes))
	rels := make([]uint64, len(d.Rels))
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for i := range ids {
			tx.NextStatement()
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			ids[i] = id
		}
		for i, rel := range d.Rels {
			tx.NextStatement()
			id, err := tx.CreateRel(ctx, ids[rel.Src], ids[rel.Dst], rel.Type, rel.Weight, nil)
			if err != nil {
				return err
			}
			rels[i] = id
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	ps := g.BeginRead()
	t.Cleanup(func() { g.EndRead(ps) })
	rv, ok := g.PagedView(ps).(*paged.ReadView[string, int64])
	if !ok {
		t.Fatalf("PagedView is %T", g.PagedView(ps))
	}
	codec := g.WeightCodec()
	var revoked atomic.Bool
	src, err := search.NewCursorSource(search.CursorConfig[int64]{
		Kernel: g.Kernel(), Snapshot: rv.Snapshot(),
		Decode: func(b []byte) (int64, error) {
			w, _, err := codec.Decode(b)
			return w, err
		},
		Revoked: revoked.Load,
	})
	if err != nil {
		t.Fatalf("NewCursorSource: %v", err)
	}
	t.Cleanup(src.Close)

	type keyed struct {
		node graph.NodeID
		tok  uint32
		seg  int
		arc  search.Arc[int64]
	}
	out := make([]keyed, 0, len(d.Rels))
	in := make([]keyed, 0, len(d.Rels))
	for i, rel := range d.Rels {
		tok, ok, err := g.Tokens().Lookup(ctx, record.TokenRelType, rel.Type)
		if err != nil || !ok {
			t.Fatalf("type %q: %t, %v", rel.Type, ok, err)
		}
		from, to := graph.NodeID(ids[rel.Src]), graph.NodeID(ids[rel.Dst])
		loop := 0
		if from == to {
			loop = 1
		}
		out = append(out, keyed{from, tok, loop, search.Arc[int64]{To: to, Weight: rel.Weight, Rel: rels[i]}})
		in = append(in, keyed{to, tok, 1 - loop, search.Arc[int64]{To: from, Weight: rel.Weight, Rel: rels[i]}})
	}
	order := func(a, b keyed) int {
		return cmp.Or(cmp.Compare(a.node, b.node), cmp.Compare(a.tok, b.tok), cmp.Compare(a.seg, b.seg),
			cmp.Compare(a.arc.To, b.arc.To), cmp.Compare(a.arc.Rel, b.arc.Rel))
	}
	slices.SortFunc(out, order)
	slices.SortFunc(in, order)
	f := &sourceconf.Fixture[int64]{
		Source: src, Out: map[graph.NodeID][]search.Arc[int64]{}, In: map[graph.NodeID][]search.Arc[int64]{},
		Revoke: func() { revoked.Store(true) },
	}
	for _, k := range out {
		f.Out[k.node] = append(f.Out[k.node], k.arc)
	}
	for _, k := range in {
		f.In[k.node] = append(f.In[k.node], k.arc)
	}
	for _, id := range ids {
		f.Nodes = append(f.Nodes, graph.NodeID(id))
	}
	hw := g.Kernel().NodeIDHighWater()
	f.Absent = []graph.NodeID{graph.NodeID(hw), graph.NodeID(hw + 3)}
	return f
}
