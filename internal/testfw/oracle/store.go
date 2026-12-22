package oracle

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// StoreWeight is the set of weight types [LoadStore] accepts: those with a
// default codec in storetest.
type StoreWeight interface{ int64 | float64 }

// LoadedStore is a paged store holding a generated graph, with a read snapshot
// pinned until the test ends. It belongs to the test goroutine; the kernel and
// the snapshot may be read concurrently.
type LoadedStore[W StoreWeight] struct {
	// Graph is the loaded graph in the store's id space: ids are store node
	// ids, ghost slots are ids without a visible node, and arcs are ordered by
	// (source, target, relationship id), the run order of storecsr.Build. N
	// ends at the largest visible node, so trailing ghost slots are absent.
	Graph *Graph[W]
	// ID maps the ids of the original graph to store ids; a ghost slot maps to
	// the id of a deleted node.
	ID []graph.NodeID
	// Rels holds the relationship id of each arc of Graph.
	Rels []uint64
	// Snapshot is the pinned snapshot.
	Snapshot mvcc.Snapshot
	// Store is the loaded store, for queries and further writes.
	Store *storetest.Store[string, W]

	paged *paged.Graph[string, W]
}

// TypeName returns the relationship type name [LoadStore] gives to type index
// k ([Arc.Type]).
func TypeName(k int) string { return fmt.Sprintf("T%d", k) }

// LoadStore writes g into a fresh storetest store — nodes in id order, one
// relationship per arc in arc order, and the ghost slots as nodes deleted by a
// second transaction — and pins a snapshot. The store is closed when t ends;
// storetest's epilogue then crashes, recovers and checks it.
func LoadStore[W StoreWeight](t testing.TB, env *testfw.Env, g *Graph[W], opts ...storetest.Option) *LoadedStore[W] {
	t.Helper()
	s := storetest.Open[string, W](t, env, opts...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.Close(ctx); err != nil {
			t.Errorf("oracle: store close: %v", err)
		}
	})
	ctx := context.Background()
	pg := s.Graph()
	ids := make([]uint64, g.N)
	rels := make([]uint64, len(g.Arcs))
	err := pg.Update(ctx, func(tx *paged.Tx[string, W]) (err error) {
		for i := range ids {
			tx.NextStatement()
			if ids[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
		}
		for i, a := range g.Arcs {
			tx.NextStatement()
			if rels[i], err = tx.CreateRel(ctx, ids[a.From], ids[a.To], TypeName(a.Type), a.W, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("oracle: load store: %v", err)
	}
	if slices.Contains(g.Ghost, true) {
		err = pg.Update(ctx, func(tx *paged.Tx[string, W]) error {
			for i, ghost := range g.Ghost {
				if !ghost {
					continue
				}
				tx.NextStatement()
				if err := tx.DeleteNode(ctx, ids[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("oracle: delete the ghost slots: %v", err)
		}
	}
	ls := &LoadedStore[W]{Store: s, paged: pg}
	ls.place(g, ids, rels)

	rs := pg.BeginRead()
	t.Cleanup(func() { pg.EndRead(rs) })
	rv, ok := pg.PagedView(rs).(*paged.ReadView[string, W])
	if !ok {
		t.Fatalf("oracle: PagedView is %T", pg.PagedView(rs))
	}
	ls.Snapshot = rv.PagedSnapshot()
	return ls
}

// place builds the model of the store: g in the id space of ids.
func (ls *LoadedStore[W]) place(g *Graph[W], ids, rels []uint64) {
	m := g.Clone()
	visible := map[graph.NodeID]bool{}
	m.N = 0
	ls.ID = make([]graph.NodeID, len(ids))
	for i, id := range ids {
		ls.ID[i] = graph.NodeID(id)
		if len(g.Ghost) == 0 || !g.Ghost[i] {
			visible[graph.NodeID(id)] = true
			m.N = max(m.N, int(id)+1) //nolint:gosec // a store of a test graph has few ids
		}
	}
	m.Ghost = make([]bool, m.N)
	for i := range m.Ghost {
		m.Ghost[i] = !visible[nid(i)]
	}
	order := make([]int, len(g.Arcs))
	for i, a := range g.Arcs {
		order[i] = i
		m.Arcs[i].From, m.Arcs[i].To = ls.ID[a.From], ls.ID[a.To]
	}
	if g.N > 0 {
		m.Source, m.Target = ls.ID[g.Source], ls.ID[g.Target]
	}
	m.NLeft = 0
	slices.SortFunc(order, func(i, j int) int {
		a, b := m.Arcs[i], m.Arcs[j]
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(rels[i], rels[j]))
	})
	arcs := make([]Arc[W], len(order))
	ls.Rels = make([]uint64, len(order))
	for k, i := range order {
		arcs[k], ls.Rels[k] = m.Arcs[i], rels[i]
	}
	m.Arcs = arcs
	ls.Graph = m
}

// decoder returns the weight decoder of the store.
func (ls *LoadedStore[W]) decoder() storecsr.WeightDecoder[W] {
	codec := ls.paged.WeightCodec()
	return func(b []byte) (W, error) {
		w, _, err := codec.Decode(b)
		return w, err
	}
}

// CSRSource returns the projection source every ...Store entry point takes, at
// the pinned snapshot, with weights. revoked, which may be nil, reports a
// revoked snapshot.
func (ls *LoadedStore[W]) CSRSource(revoked func() bool) storecsr.Source[W] {
	return storecsr.Source[W]{Kernel: ls.paged.Kernel(), Snapshot: ls.Snapshot, Decode: ls.decoder(), Revoked: revoked}
}

// CursorSource returns a search.CursorSource over the pinned snapshot, with
// weights and every relationship type, closed when t ends.
func (ls *LoadedStore[W]) CursorSource(t testing.TB) NamedSource[W] {
	t.Helper()
	src, err := search.NewCursorSource(search.CursorConfig[W]{
		Kernel: ls.paged.Kernel(), Snapshot: ls.Snapshot, Decode: ls.decoder(),
	})
	if err != nil {
		t.Fatalf("oracle: cursor source: %v", err)
	}
	t.Cleanup(src.Close)
	return NamedSource[W]{Name: "CursorSource", Source: src}
}

// Sources returns the two adjacency sources of ls.Graph: a CSRSource over its
// CSR and the CursorSource of the store.
func (ls *LoadedStore[W]) Sources(t testing.TB) []NamedSource[W] {
	t.Helper()
	return []NamedSource[W]{ls.Graph.CSRSource(t), ls.CursorSource(t)}
}

// Project returns the CSR a ...Store entry point projects from the store with
// proj, built with storecsr.Build and the CSR transformations, after checking
// that it holds exactly the arcs of the model: ids are store ids, Order counts
// the visible nodes, and ProjectUndirected is the symmetric projection of the
// outgoing one.
func (ls *LoadedStore[W]) Project(t testing.TB, proj search.Projection) *csr.CSR[W] {
	t.Helper()
	acct := NewAccount(t, 0)
	c, err := storecsr.Build(context.Background(), ls.CSRSource(nil), storecsr.Filter{}, acct)
	if err != nil {
		t.Fatalf("oracle: project the store: %v", err)
	}
	t.Cleanup(c.Release)
	model := ls.Graph
	switch proj {
	case search.ProjectIncoming:
		c, model = c.BuildReverse(), model.Reverse()
	case search.ProjectUndirected:
		c, model = c.BuildSymmetric(), model.Symmetric()
	}
	if err := SameArcs(model, FromCSR(c)); err != nil {
		t.Fatalf("oracle: the %s projection differs from the model: %v", proj, err)
	}
	if got, want := c.Order(), uint64(nid(model.Order())); got != want {
		t.Fatalf("oracle: the %s projection has order %d, want %d", proj, got, want)
	}
	return c
}

// DuelStore checks a ...Store entry point: its result over the store with proj
// must be [Identical] to that of the CSR entry point over [LoadedStore.Project],
// and the memory account must be empty afterwards.
func DuelStore[W StoreWeight, R any](t *testing.T, ls *LoadedStore[W], proj search.Projection,
	onCSR func(ctx context.Context, c *csr.CSR[W]) (R, error),
	onStore func(ctx context.Context, src storecsr.Source[W], filter storecsr.Filter, budget *memtrack.Account) (R, error),
) {
	t.Helper()
	want, wantErr := onCSR(context.Background(), ls.Project(t, proj))
	acct := NewAccount(t, 0)
	got, err := onStore(context.Background(), ls.CSRSource(nil), storecsr.Filter{}, acct)
	if err := judge(want, got, wantErr, err, nil); err != nil {
		t.Errorf("store entry point against the CSR entry point on the %s projection: %v", proj, err)
	}
	if n := acct.Used(); n != 0 {
		t.Errorf("%d bytes still reserved after the run", n)
	}
}
