package storecsr_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Label and relationship-type names the loader assigns, deterministically,
// so that filters select a known subset.
const (
	labelEven  = "Even"  // nodes whose key is even
	labelThree = "Three" // nodes whose key is a multiple of three
	typeA      = "A"     // relationships with an even creation index
	typeB      = "B"     // relationships with an odd creation index
)

// arc is one relationship the loader created, in store ids.
type arc struct {
	src, dst uint64
	rel      uint64
	w        int64
	typ      string
}

// loaded is a paged store holding a shape, and the log of what was created.
type loaded[W any] struct {
	g     *paged.Graph[int, W]
	ids   map[int]uint64 // shape key → store node id
	keys  map[uint64]int // store node id → shape key
	arcs  []arc
	maxID uint64 // largest store node id created
}

// mode is one store configuration of the parity matrix.
type mode struct {
	name     string
	weighted bool              // the store has a weight codec
	copyMode record.WeightCopy // D18 weight copy selection
	decode   bool              // the projection decodes weights
}

var modes = []mode{
	{name: "weighted-copy", weighted: true, copyMode: record.WeightCopyDefault, decode: true},
	{name: "weighted-nocopy", weighted: true, copyMode: record.WeightCopyOff, decode: true},
	{name: "weighted-nodecode", weighted: true, copyMode: record.WeightCopyDefault, decode: false},
	{name: "unweighted", weighted: false, decode: false},
}

// openStore opens an in-memory paged store (D3a) and closes it with t.
func openStore[W any](t testing.TB, m mode) *paged.Graph[int, W] {
	t.Helper()
	ctx := context.Background()
	cfg := paged.Config[int, W]{Codec: txn.NewIntCodec(), Weightless: !m.weighted}
	if m.weighted {
		wc, ok := any(txn.NewInt64WeightCodec()).(txn.WeightCodec[W])
		if !ok {
			t.Fatalf("weighted mode needs W = int64")
		}
		cfg.WeightCodec = wc
	}
	opts := &paged.Options{WeightCopy: m.copyMode, PageCacheBytes: 4 << 20}
	g, err := paged.OpenInMemory(ctx, cfg, opts)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// shapeEdge is one adjacency slot of a shape.
type shapeEdge struct {
	src, dst int
	w        int64
}

// shapeContent returns the keys and the arcs of a shape generator's graph,
// sorted, read through its adjacency-list copy (lpgtest.ToAdjList).
func shapeContent(t testing.TB, lg *lpg.Graph[int, int64]) (keys []int, edges []shapeEdge) {
	t.Helper()
	adj := lpgtest.ToAdjList(t, lg)
	m := adj.Mapper()
	m.Walk(func(id graph.NodeID, k int) bool {
		keys = append(keys, k)
		nb, ws := adj.LoadEntry(id)
		for i, d := range nb {
			dk, ok := m.Resolve(d)
			if !ok {
				t.Fatalf("unresolved neighbour %d", d)
			}
			var w int64
			if ws != nil {
				w = ws[i]
			}
			edges = append(edges, shapeEdge{src: k, dst: dk, w: w})
		}
		return true
	})
	slices.Sort(keys)
	slices.SortStableFunc(edges, func(a, b shapeEdge) int {
		return cmp.Or(cmp.Compare(a.src, b.src), cmp.Compare(a.dst, b.dst), cmp.Compare(a.w, b.w))
	})
	return keys, edges
}

// load writes keys and edges into a fresh store of mode m in one
// transaction. W is int64 for a weighted store and any type otherwise; wOf
// converts a shape weight.
func load[W any](t testing.TB, m mode, keys []int, edges []shapeEdge, wOf func(int64) W) *loaded[W] {
	t.Helper()
	g := openStore[W](t, m)
	l := &loaded[W]{g: g}
	err := g.Update(context.Background(), func(tx *paged.Tx[int, W]) error {
		ctx := context.Background()
		l.ids = make(map[int]uint64, len(keys))
		l.keys = make(map[uint64]int, len(keys))
		l.arcs = l.arcs[:0]
		l.maxID = 0
		for _, k := range keys {
			var labels []string
			if k%2 == 0 {
				labels = append(labels, labelEven)
			}
			if k%3 == 0 {
				labels = append(labels, labelThree)
			}
			id, created, err := tx.CreateKeyedNode(ctx, k, labels, nil)
			if err != nil {
				return err
			}
			if !created {
				return errors.New("duplicate key")
			}
			l.ids[k] = id
			l.keys[id] = k
			l.maxID = max(l.maxID, id)
		}
		for i, e := range edges {
			typ := typeA
			if i%2 == 1 {
				typ = typeB
			}
			w := e.w
			if !m.weighted {
				w = 0
			}
			s, d := l.ids[e.src], l.ids[e.dst]
			rel, err := tx.CreateRel(ctx, s, d, typ, wOf(w), nil)
			if err != nil {
				return err
			}
			l.arcs = append(l.arcs, arc{src: s, dst: d, rel: rel, w: w, typ: typ})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return l
}

// pin opens a read snapshot of g, released with t, and returns its source.
func pin[W any](t testing.TB, g *paged.Graph[int, W], decode storecsr.WeightDecoder[W]) storecsr.Source[W] {
	t.Helper()
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	v, ok := g.PagedView(s).(*paged.ReadView[int, W])
	if !ok || v == nil {
		t.Fatalf("PagedView: %T", g.PagedView(s))
	}
	return storecsr.Source[W]{
		Kernel:   g.Kernel(),
		Snapshot: v.PagedSnapshot(),
		Decode:   decode,
		Revoked:  func() bool { return g.CheckSnapshot(s) != nil },
	}
}

// int64Decoder decodes the store's int64 weight encoding.
func int64Decoder() storecsr.WeightDecoder[int64] {
	c := txn.NewInt64WeightCodec()
	return func(enc []byte) (int64, error) {
		v, _, err := c.Decode(enc)
		return v, err
	}
}

// tokenIDs returns the record token ids of names (lpg id + 1); a name the
// store never interned maps to an id no node or relationship carries.
func tokenIDs[W any](t testing.TB, g *paged.Graph[int, W], rel bool, names ...string) []uint32 {
	t.Helper()
	ctx := context.Background()
	out := make([]uint32, 0, len(names))
	for _, n := range names {
		var id lpg.LabelID
		var ok bool
		var err error
		if rel {
			id, ok, err = g.TokenIDs().RelType(ctx, n)
		} else {
			id, ok, err = g.TokenIDs().Label(ctx, n)
		}
		if err != nil {
			t.Fatalf("token %q: %v", n, err)
		}
		if !ok {
			out = append(out, 1<<30)
			continue
		}
		out = append(out, uint32(id)+1)
	}
	return out
}

// expected is the projection the model predicts.
type expected struct {
	vertices []uint64
	edges    []graph.NodeID
	handles  []uint64
	weights  []int64 // nil when no weights column is expected
	order    uint64
}

// project computes the expected projection of arcs over nodes, keeping the nodes keep selects and the arcs
// whose type typeOK selects and whose endpoints are kept. visibleMax is the
// largest node id visible at the snapshot, or -1 for none.
func project(nodes []uint64, arcs []arc, visibleMax int64, keep func(uint64) bool, typeOK func(string) bool, weights bool) expected {
	var e expected
	n := uint64(visibleMax + 1)
	e.vertices = make([]uint64, n+1)
	for _, id := range nodes {
		if keep(id) {
			e.order++
		}
	}
	kept := make([]arc, 0, len(arcs))
	for _, a := range arcs {
		if typeOK(a.typ) && keep(a.src) && keep(a.dst) {
			kept = append(kept, a)
		}
	}
	slices.SortFunc(kept, func(a, b arc) int {
		return cmp.Or(cmp.Compare(a.src, b.src), cmp.Compare(a.dst, b.dst), cmp.Compare(a.rel, b.rel))
	})
	weights = weights && len(kept) > 0 // no projected arc: nil weights column
	for _, a := range kept {
		e.vertices[a.src+1]++
		e.edges = append(e.edges, graph.NodeID(a.dst))
		e.handles = append(e.handles, a.rel)
		if weights {
			e.weights = append(e.weights, a.w)
		}
	}
	for i := 1; i < len(e.vertices); i++ {
		e.vertices[i] += e.vertices[i-1]
	}
	return e
}

// checkCSR compares c with want; wOf maps a CSR weight to int64.
func checkCSR[W any](t testing.TB, c *csr.CSR[W], want *expected, wOf func(W) int64) {
	t.Helper()
	if got := c.VerticesSlice(); !slices.Equal(got, want.vertices) {
		t.Fatalf("vertices = %v, want %v", got, want.vertices)
	}
	if got := c.EdgesSlice(); !slices.Equal(got, want.edges) && (len(got) != 0 || len(want.edges) != 0) {
		t.Fatalf("edges = %v, want %v", got, want.edges)
	}
	if got := c.HandlesSlice(); !slices.Equal(got, want.handles) && (len(got) != 0 || len(want.handles) != 0) {
		t.Fatalf("handles = %v, want %v", got, want.handles)
	}
	gotW := c.WeightsSlice()
	if want.weights == nil {
		if gotW != nil {
			t.Fatalf("weights = %v, want nil", gotW)
		}
	} else {
		conv := make([]int64, len(gotW))
		for i, w := range gotW {
			conv[i] = wOf(w)
		}
		if !slices.Equal(conv, want.weights) {
			t.Fatalf("weights = %v, want %v", conv, want.weights)
		}
	}
	if c.Order() != want.order {
		t.Fatalf("Order = %d, want %d", c.Order(), want.order)
	}
	if c.Size() != uint64(len(want.edges)) {
		t.Fatalf("Size = %d, want %d", c.Size(), len(want.edges))
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !c.RunsOrdered() {
		t.Fatal("runs not ordered by (destination, handle)")
	}
}

// newAccount returns a memory account bounded by limit bytes (0: unbounded).
func newAccount(t testing.TB, limit int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(limit, 0)
	if err != nil {
		t.Fatalf("NewBudget(%d): %v", limit, err)
	}
	a, err := b.Account("csr-projection")
	if err != nil {
		t.Fatalf("Account: %v", err)
	}
	return a
}

// smallShapes is the shape matrix of the parity tests: directed, parallel
// arcs, self-loops, isolated nodes, an empty graph and a random graph.
func smallShapes() []shapegen.Shape[int, int64] {
	return []shapegen.Shape[int, int64]{
		shapegen.EmptyGraph(),
		shapegen.SingleNode(),
		shapegen.IsolatedOnly(4),
		shapegen.Path(6),
		shapegen.Cycle(5, true),
		shapegen.Star(7, true),
		shapegen.Complete(5, true),
		shapegen.ParallelDigon(3),
		shapegen.UniversalSelfLoops(4, true),
		shapegen.SingleEdge(true, true),
		shapegen.ErdosRenyiNM(40, 120, 7),
		shapegen.NegativeWeightAcyclic(12, 50, 3),
	}
}
