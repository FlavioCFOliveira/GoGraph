package projection_test

// Shared helpers: contexts, the model-driven store, the model's arcs and the
// arcs of a CSR.

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// opTimeout bounds the engine work of one test.
const opTimeout = 5 * time.Minute

// graphT is the store-backed graph of every store test.
type graphT = paged.Graph[string, int64]

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// closeStore closes the open incarnation of s and fails the test on error.
func closeStore(ctx context.Context, t testing.TB, s *storetest.Store[string, int64]) {
	t.Helper()
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// pinned is a snapshot of a graph pinned for the duration of a test step.
type pinned struct {
	snap *paged.Snapshot
	rv   *paged.ReadView[string, int64]
	g    *graphT
	once sync.Once
}

// pin opens a snapshot of g, released by done or, at the latest, by a cleanup
// that runs before the store's epilogue.
func pin(t testing.TB, g *graphT) *pinned {
	t.Helper()
	snap := g.BeginRead()
	rv, ok := g.PagedView(snap).(*paged.ReadView[string, int64])
	if !ok || rv == nil {
		g.EndRead(snap)
		t.Fatal("PagedView of a BeginRead snapshot is not a *paged.ReadView")
	}
	p := &pinned{snap: snap, rv: rv, g: g}
	t.Cleanup(p.done)
	return p
}

// done releases the snapshot; later calls do nothing.
func (p *pinned) done() { p.once.Do(func() { p.g.EndRead(p.snap) }) }

// decodeWeight is the storecsr weight decoder of the int64-weighted stores.
func decodeWeight(enc []byte) (int64, error) {
	w, _, err := txn.NewInt64WeightCodec().Decode(enc)
	return w, err
}

// source returns the storecsr source of the pinned snapshot p.
func source(p *pinned) storecsr.Source[int64] {
	return storecsr.Source[int64]{Kernel: p.g.Kernel(), Snapshot: p.rv.Snapshot(), Decode: decodeWeight}
}

// trackingAccount returns an account of a budget that tracks without refusing.
func trackingAccount(t testing.TB, name string) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account(name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// prelude is the explicit structure written before the random workload:
// node ids a, b, c with a→b, b→a (a reciprocal pair), a→a (a self-loop) and
// b→c twice (parallel relationships).
type prelude struct{ a, b, c uint64 }

// openDuelStore opens a model-checked store, writes the prelude to the store
// and the model, then a random workload of node and relationship writes and
// deletes (no schema change) through the model driver, and returns the store,
// the prelude and the acknowledged model version.
func openDuelStore(t *testing.T, env *testfw.Env) (*storetest.Store[string, int64], prelude, uint64) {
	t.Helper()
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env, storetest.WithModel())
	g, m := s.Graph(), s.Model()
	var p prelude
	mtx := m.Begin()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]uint64, 3)
	for i := range ids {
		if ids[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := mtx.CreateNode(ids[i], nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	p.a, p.b, p.c = ids[0], ids[1], ids[2]
	for _, rel := range []struct {
		src, dst uint64
		w        int64
	}{{p.a, p.b, 3}, {p.b, p.a, 5}, {p.a, p.a, 7}, {p.b, p.c, 11}, {p.b, p.c, 13}} {
		id, err := tx.CreateRel(ctx, rel.src, rel.dst, "PRE", rel.w, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := mtx.CreateRel(id, rel.src, rel.dst, "PRE", rel.w, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	s.Ack(mtx.Commit())
	d := storetest.Driver(s)
	w := randgen.Workload(r, randgen.WorkloadSpec{Txs: testfw.AtLeast(r, 40), MaxOps: 10, RollbackProb: 0.1, MaxValueBytes: 16})
	if err := d.Run(ctx, w); err != nil {
		t.Fatalf("workload: %v", err)
	}
	return s, p, d.Acked()
}

// arc is one projected relationship: its target, relationship id and weight.
type arc struct {
	dst    uint64
	handle uint64
	w      int64
}

func compareArcs(a, b arc) int {
	if c := cmp.Compare(a.dst, b.dst); c != 0 {
		return c
	}
	return cmp.Compare(a.handle, b.handle)
}

// filterSpec is a projection filter by names, resolved to token ids by
// tokens.
type filterSpec struct {
	labels, types []string
}

// modelArcs returns, per source node id, the arcs model version v projects
// under f, the projected node count, and the largest live node id (−1: none).
func modelArcs(v *model.View[string, int64], f filterSpec) (map[uint64][]arc, int, int64) {
	projected := map[uint64]bool{}
	maxID := int64(-1)
	for _, id := range v.NodeIDs() {
		maxID = max(maxID, int64(id))
		n, _ := v.Node(id)
		if len(f.labels) == 0 || slices.ContainsFunc(n.Labels, func(l string) bool { return slices.Contains(f.labels, l) }) {
			projected[id] = true
		}
	}
	out := map[uint64][]arc{}
	for _, id := range v.RelIDs() {
		rel, _ := v.Rel(id)
		if len(f.types) > 0 && !slices.Contains(f.types, rel.Type) {
			continue
		}
		if !projected[rel.Src] || !projected[rel.Dst] {
			continue
		}
		out[rel.Src] = append(out[rel.Src], arc{dst: rel.Dst, handle: id, w: rel.Weight})
	}
	for k := range out {
		slices.SortFunc(out[k], compareArcs)
	}
	return out, len(projected), maxID
}

// csrArcs returns the arcs of node u of c, in the CSR's order.
func csrArcs[W any](c *csr.CSR[W], u uint64, weight func(W) int64) []arc {
	vs, es, hs, ws := c.VerticesSlice(), c.EdgesSlice(), c.HandlesSlice(), c.WeightsSlice()
	var out []arc
	for i := vs[u]; i < vs[u+1]; i++ {
		a := arc{dst: uint64(es[i])}
		if hs != nil {
			a.handle = hs[i]
		}
		if ws != nil {
			a.w = weight(ws[i])
		}
		out = append(out, a)
	}
	return out
}

// requireProjection fails t unless c holds exactly the arcs want lists per
// node id, over an id space of maxID+1 ids, with order projected nodes.
func requireProjection(t testing.TB, what string, c *csr.CSR[int64], want map[uint64][]arc, order int, maxID int64) {
	t.Helper()
	if err := c.Validate(); err != nil {
		t.Fatalf("%s: malformed CSR: %v", what, err)
	}
	if got, w := uint64(c.MaxNodeID()), uint64(maxID+1); got != w {
		t.Fatalf("%s: MaxNodeID %d, want %d (largest live node id + 1)", what, got, w)
	}
	if c.Order() != uint64(order) {
		t.Errorf("%s: Order %d, want %d projected nodes", what, c.Order(), order)
	}
	size := 0
	for u := range uint64(c.MaxNodeID()) {
		got := csrArcs(c, u, func(w int64) int64 { return w })
		if !slices.Equal(got, want[u]) {
			t.Errorf("%s: node %d arcs %v, model %v", what, u, got, want[u])
		}
		size += len(want[u])
	}
	if c.Size() != uint64(size) {
		t.Errorf("%s: Size %d, want %d", what, c.Size(), size)
	}
	if t.Failed() {
		t.FailNow()
	}
}

// resolve maps f's names to token ids; a name with no token maps to an id no
// entity carries.
func resolve(ctx context.Context, t testing.TB, g *graphT, f filterSpec) storecsr.Filter {
	t.Helper()
	var out storecsr.Filter
	for _, l := range f.labels {
		out.Labels = append(out.Labels, tokenOf(ctx, t, g, record.TokenLabel, l))
	}
	for _, ty := range f.types {
		out.Types = append(out.Types, tokenOf(ctx, t, g, record.TokenRelType, ty))
	}
	return out
}

// tokenOf returns the token id of name, or an id above every existing token
// when the name has none.
func tokenOf(ctx context.Context, t testing.TB, g *graphT, kind record.TokenKind, name string) uint32 {
	t.Helper()
	id, ok, err := g.Tokens().Lookup(ctx, kind, name)
	if err != nil {
		t.Fatalf("token %q: %v", name, err)
	}
	if !ok {
		return 1 << 30
	}
	return id
}

// randomFilter draws a filter over the labels and types of model version v:
// no filter one time in four, otherwise random subsets.
func randomFilter(r *rand.Rand, v *model.View[string, int64]) filterSpec {
	var f filterSpec
	if r.IntN(4) == 0 {
		return f
	}
	labels, types := map[string]bool{}, map[string]bool{}
	for _, id := range v.NodeIDs() {
		n, _ := v.Node(id)
		for _, l := range n.Labels {
			labels[l] = true
		}
	}
	for _, id := range v.RelIDs() {
		rel, _ := v.Rel(id)
		types[rel.Type] = true
	}
	for _, l := range sortedKeys(labels) {
		if r.IntN(2) == 0 {
			f.labels = append(f.labels, l)
		}
	}
	for _, ty := range sortedKeys(types) {
		if r.IntN(2) == 0 {
			f.types = append(f.types, ty)
		}
	}
	return f
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// randomCSR returns a CSR over n node ids with e arcs (self-loops and
// parallel arcs included) and weights drawn by gen, its runs ordered.
func randomCSR[W any](r *rand.Rand, n, e int, gen func(*rand.Rand) W) *csr.CSR[W] {
	src := make([]int, e)
	for i := range src {
		src[i] = r.IntN(n)
	}
	slices.Sort(src)
	vertices := make([]uint64, n+1)
	edges := make([]graph.NodeID, e)
	var weights []W
	if gen != nil {
		weights = make([]W, e)
	}
	for i, s := range src {
		vertices[s+1]++
		edges[i] = graph.NodeID(r.IntN(n))
		if gen != nil {
			weights[i] = gen(r)
		}
	}
	for i := 1; i <= n; i++ {
		vertices[i] += vertices[i-1]
	}
	csr.OrderRuns(vertices, edges, weights, nil)
	return csr.FromArrays(vertices, edges, weights, uint64(n), uint64(e))
}

// describe renders a filter for a failure message.
func (f filterSpec) String() string { return fmt.Sprintf("labels=%q types=%q", f.labels, f.types) }
