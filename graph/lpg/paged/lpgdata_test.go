package paged_test

// lpgdata_test.go — regression tests of sprint 382 decisions D563–D565: the
// label, property and edge mutators, the batch brackets and the label and
// property readers of an *lpg.Graph on the paged engine reach the store.
//
// Before the fix (task 3504 FINDING 5257) SetNodeLabel, SetNodeProperty and
// SetEdgeProperty returned nil while writing only the in-memory skeleton: the
// store never held the label or property, so a paged.Tx (and every durable
// reopen) missed it. Every test below reads the store through a paged.Tx, not
// through the lpg surface alone, so it fails on that behaviour.

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// backedEngine opens a paged-backed lpg.Graph and its paged.Graph.
type backedEngine struct {
	name string
	open func(t *testing.T) (*lpg.Graph[int, int64], *paged.Graph[int, int64])
}

// backedEngines returns the two store-backed constructors.
func backedEngines() []backedEngine {
	return []backedEngine{
		{name: "paged.OpenInMemory", open: func(t *testing.T) (*lpg.Graph[int, int64], *paged.Graph[int, int64]) {
			pg, err := paged.OpenInMemory(t.Context(), paged.Config[int, int64]{
				Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec(),
			}, smallPaged())
			if err != nil {
				t.Fatalf("OpenInMemory: %v", err)
			}
			g := pg.LPG()
			t.Cleanup(func() { closeGraph(t, g) })
			return g, pg
		}},
		{name: "store.OpenPaged", open: func(t *testing.T) (*lpg.Graph[int, int64], *paged.Graph[int, int64]) {
			o := openDurable(t, filepath.Join(t.TempDir(), "db"))
			t.Cleanup(func() { mustCloseOpened(t, o) })
			return o.Graph(), o.Paged()
		}},
	}
}

// openDurable opens (or creates) the paged store in dir.
func openDurable(t *testing.T, dir string) *store.Opened[int, int64] {
	t.Helper()
	o, err := store.OpenPaged(dir, store.Options[int, int64]{
		Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, smallPaged())
	if err != nil {
		t.Fatalf("OpenPaged: %v", err)
	}
	return o
}

// mustCloseOpened closes o with a bounded deadline (closeOpened,
// errors_test.go), failing the test on error.
func mustCloseOpened(t *testing.T, o *store.Opened[int, int64]) {
	t.Helper()
	if err := closeOpened(t, o); err != nil {
		t.Errorf("Opened.CloseCtx: %v", err)
	}
}

// storeProbe reads the store directly through paged transactions that never
// commit: each check runs in its own transaction, rolled back at once, so a
// probe holds no claim a later write of the test would conflict with.
type storeProbe struct {
	t  *testing.T
	pg *paged.Graph[int, int64]
}

// probe returns a storeProbe on pg.
func probe(t *testing.T, pg *paged.Graph[int, int64]) *storeProbe {
	return &storeProbe{t: t, pg: pg}
}

// in runs fn in a fresh transaction and rolls it back.
func (p *storeProbe) in(fn func(ctx context.Context, tx *paged.Tx[int, int64])) {
	p.t.Helper()
	ctx := context.Background()
	tx, err := p.pg.Begin(ctx)
	if err != nil {
		p.t.Fatalf("Begin: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			p.t.Errorf("probe Rollback: %v", err)
		}
	}()
	fn(ctx, tx)
}

// node returns the store id of key, and whether it exists.
func (p *storeProbe) node(key int) (id uint64, ok bool) {
	p.t.Helper()
	p.in(func(ctx context.Context, tx *paged.Tx[int, int64]) {
		var err error
		if id, ok, err = tx.NodeID(ctx, key); err != nil {
			p.t.Fatalf("NodeID(%d): %v", key, err)
		}
	})
	return id, ok
}

// hasLabel reports whether the store's node key carries label, by adding it
// in a probe transaction: added=false proves it was there.
func (p *storeProbe) hasLabel(key int, label string) (has bool) {
	p.t.Helper()
	p.in(func(ctx context.Context, tx *paged.Tx[int, int64]) {
		id, ok, err := tx.NodeID(ctx, key)
		if err != nil || !ok {
			p.t.Fatalf("NodeID(%d) = %v, %v", key, ok, err)
		}
		added, err := tx.AddLabel(ctx, id, label)
		if err != nil {
			p.t.Fatalf("AddLabel(%d, %q): %v", key, label, err)
		}
		has = !added
	})
	return has
}

// hasNodeProp reports whether the store's node key has property k, by
// removing it in a probe transaction.
func (p *storeProbe) hasNodeProp(key int, k string) (has bool) {
	p.t.Helper()
	p.in(func(ctx context.Context, tx *paged.Tx[int, int64]) {
		id, ok, err := tx.NodeID(ctx, key)
		if err != nil || !ok {
			p.t.Fatalf("NodeID(%d) = %v, %v", key, ok, err)
		}
		if has, err = tx.RemoveNodeProperty(ctx, id, k); err != nil {
			p.t.Fatalf("RemoveNodeProperty(%d, %q): %v", key, k, err)
		}
	})
	return has
}

// hasRelProp reports whether store relationship rel has property k, by
// removing it in a probe transaction.
func (p *storeProbe) hasRelProp(rel uint64, k string) (has bool) {
	p.t.Helper()
	p.in(func(ctx context.Context, tx *paged.Tx[int, int64]) {
		var err error
		if has, err = tx.RemoveRelProperty(ctx, rel, k); err != nil {
			p.t.Fatalf("RemoveRelProperty(%d, %q): %v", rel, k, err)
		}
	})
	return has
}

// mustNil fails the test on a non-nil error.
func mustNil(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// TestLPGData_WritesReachStore writes labels and node and edge properties
// through *lpg.Graph and proves each is in the store (paged.Tx), visible to
// a fresh read (the Ctx readers, the lossy readers, a ReadView), and removed
// from the store by its remove counterpart.
func TestLPGData_WritesReachStore(t *testing.T) {
	t.Parallel()
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			g, pg := e.open(t)
			mustNil(t, "SetNodeLabel", g.SetNodeLabel(1, "A"))
			mustNil(t, "SetNodeProperty", g.SetNodeProperty(1, "p", lpg.Int64Value(7)))
			h, err := g.AddEdgeH(1, 2, 5)
			mustNil(t, "AddEdgeH", err)
			mustNil(t, "SetEdgeProperty", g.SetEdgeProperty(1, 2, "w", lpg.StringValue("x")))

			p := probe(t, pg)
			if !p.hasLabel(1, "A") {
				t.Error("store: node 1 lacks label A written by SetNodeLabel")
			}
			if !p.hasNodeProp(1, "p") {
				t.Error("store: node 1 lacks property p written by SetNodeProperty")
			}
			if !p.hasRelProp(h, "w") {
				t.Error("store: relationship lacks property w written by SetEdgeProperty")
			}

			labels, err := g.NodeLabelsCtx(ctx, 1)
			if err != nil || !slices.Equal(labels, []string{"A"}) {
				t.Errorf("NodeLabelsCtx = %v, %v; want [A], nil", labels, err)
			}
			if v, ok, err := g.NodePropertyCtx(ctx, 1, "p"); err != nil || !ok {
				t.Errorf("NodePropertyCtx = %v, %v, %v", v, ok, err)
			} else if n, _ := v.Int64(); n != 7 {
				t.Errorf("NodePropertyCtx = %d, want 7", n)
			}
			if m, err := g.EdgePropertiesCtx(ctx, 1, 2); err != nil || len(m) != 1 {
				t.Errorf("EdgePropertiesCtx = %v, %v; want {w: x}", m, err)
			} else if s, _ := m["w"].String(); s != "x" {
				t.Errorf("EdgePropertiesCtx[w] = %q, want x", s)
			}
			if !g.HasNodeLabel(1, "A") || !slices.Equal(g.NodeLabels(1), []string{"A"}) {
				t.Errorf("lossy label readers: HasNodeLabel=%v NodeLabels=%v", g.HasNodeLabel(1, "A"), g.NodeLabels(1))
			}
			if v, ok := g.GetEdgeProperty(1, 2, "w"); !ok || v.Kind() != lpg.PropString {
				t.Errorf("GetEdgeProperty = %v, %v", v, ok)
			}
			snap := g.BeginRead()
			rv := g.ReadAt(snap)
			if !rv.HasNodeLabel(1, "A") || len(rv.NodeProperties(1)) != 1 || len(rv.EdgePropertiesByHandle(1, 2, h)) != 1 {
				t.Errorf("ReadView: labels=%v props=%v relprops=%v", rv.NodeLabels(1), rv.NodeProperties(1), rv.EdgePropertiesByHandle(1, 2, h))
			}
			g.EndRead(snap)

			mustNil(t, "RemoveNodeLabel", g.RemoveNodeLabel(1, "A"))
			mustNil(t, "DelNodeProperty", g.DelNodeProperty(1, "p"))
			mustNil(t, "DelEdgeProperty", g.DelEdgeProperty(1, 2, "w"))
			p2 := probe(t, pg)
			if p2.hasLabel(1, "A") || p2.hasNodeProp(1, "p") || p2.hasRelProp(h, "w") {
				t.Error("store still holds a label or property after its remove counterpart")
			}
			if l, err := g.NodeLabelsCtx(ctx, 1); err != nil || l != nil {
				t.Errorf("NodeLabelsCtx after RemoveNodeLabel = %v, %v; want nil, nil", l, err)
			}
		})
	}
}

// TestLPGData_SurvivesReopen proves the routed writes are durable: written
// through *lpg.Graph on store.OpenPaged, they are read back after Close and
// reopen.
func TestLPGData_SurvivesReopen(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "db")
	o := openDurable(t, dir)
	g := o.Graph()
	mustNil(t, "SetNodeLabel", g.SetNodeLabel(1, "A"))
	mustNil(t, "SetNodeProperty", g.SetNodeProperty(1, "p", lpg.StringValue("v")))
	h, err := g.AddEdgeH(1, 2, 3)
	mustNil(t, "AddEdgeH", err)
	mustNil(t, "SetEdgeProperty", g.SetEdgeProperty(1, 2, "w", lpg.BoolValue(true)))
	mustNil(t, "ApplyVersioned", g.ApplyVersioned(func(tx lpg.WriteTx) error {
		return g.Writer(tx).SetNodeLabel(3, "B")
	}))
	mustCloseOpened(t, o)

	o2 := openDurable(t, dir)
	t.Cleanup(func() { mustCloseOpened(t, o2) })
	g2, ctx := o2.Graph(), t.Context()
	if l, err := g2.NodeLabelsCtx(ctx, 1); err != nil || !slices.Equal(l, []string{"A"}) {
		t.Errorf("after reopen NodeLabelsCtx(1) = %v, %v", l, err)
	}
	if l, err := g2.NodeLabelsCtx(ctx, 3); err != nil || !slices.Equal(l, []string{"B"}) {
		t.Errorf("after reopen NodeLabelsCtx(3) = %v, %v", l, err)
	}
	if v, ok, err := g2.NodePropertyCtx(ctx, 1, "p"); err != nil || !ok {
		t.Errorf("after reopen NodePropertyCtx = %v, %v, %v", v, ok, err)
	}
	p := probe(t, o2.Paged())
	if !p.hasLabel(1, "A") || !p.hasNodeProp(1, "p") || !p.hasRelProp(h, "w") {
		t.Error("after reopen the store lacks a label or property written before Close")
	}
}

// TestLPGData_FailedWriteLeavesNothing proves a refused write — direct or in
// a batch — leaves nothing in the store, the node a label or property write
// would have created included.
func TestLPGData_FailedWriteLeavesNothing(t *testing.T) {
	t.Parallel()
	errFn := errors.New("fn failed")
	cases := []struct {
		name  string
		write func(g *lpg.Graph[int, int64]) error
		want  error
	}{
		{name: "direct zero value", want: record.ErrInvalidValue, write: func(g *lpg.Graph[int, int64]) error {
			return g.SetNodeProperty(9, "p", lpg.PropertyValue{})
		}},
		{name: "batch fn error", want: errFn, write: func(g *lpg.Graph[int, int64]) error {
			return g.ApplyVersioned(func(tx lpg.WriteTx) error {
				w := g.Writer(tx)
				if err := w.SetNodeLabel(9, "A"); err != nil {
					return err
				}
				if err := w.SetNodeProperty(9, "p", lpg.Int64Value(1)); err != nil {
					return err
				}
				return errFn
			})
		}},
		{name: "batch failed write", want: record.ErrInvalidValue, write: func(g *lpg.Graph[int, int64]) error {
			return g.ApplyAtomicallyTx(func(tx lpg.WriteTx) error {
				w := g.Writer(tx)
				if err := w.SetNodeLabel(9, "A"); err != nil {
					return err
				}
				return w.SetNodeProperty(9, "p", lpg.PropertyValue{})
			})
		}},
		{name: "batch abandoned", write: func(g *lpg.Graph[int, int64]) error {
			return g.ApplyVersioned(func(tx lpg.WriteTx) error {
				if err := g.Writer(tx).SetNodeLabel(9, "A"); err != nil {
					return err
				}
				tx.Abandon()
				return nil
			})
		}},
		{name: "durable step fails", want: errFn, write: func(g *lpg.Graph[int, int64]) error {
			return g.ApplyDurable(context.Background(), func(tx lpg.WriteTx) error {
				return g.Writer(tx).SetNodeLabel(9, "A")
			}, func() error { return errFn })
		}},
		{name: "explicit tx abandoned", write: func(g *lpg.Graph[int, int64]) error {
			tx := g.BeginVersionedTx()
			if err := g.Writer(tx).SetNodeLabel(9, "A"); err != nil {
				return err
			}
			tx.Abandon()
			g.EndVersionedTx(tx)
			return tx.Err()
		}},
	}
	for _, e := range backedEngines() {
		for _, c := range cases {
			t.Run(e.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				g, pg := e.open(t)
				mustNil(t, "AddNode", g.AddNode(1))
				err := c.write(g)
				if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
					t.Fatalf("write error = %v, want %v", err, c.want)
				}
				if _, ok := probe(t, pg).node(9); ok {
					t.Fatal("a refused write left node 9 in the store")
				}
				mustCount(t, g, 1, 0)
			})
		}
	}
}

// TestLPGData_PanicLeavesNothing proves a batch whose function panics is
// rolled back: the panic reaches the caller and nothing is in the store.
func TestLPGData_PanicLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			g, pg := e.open(t)
			func() {
				defer func() {
					if recover() == nil {
						t.Error("the panic did not reach the caller")
					}
				}()
				_ = g.ApplyVersioned(func(tx lpg.WriteTx) error {
					_ = g.Writer(tx).SetNodeLabel(9, "A")
					panic("boom")
				})
			}()
			if _, ok := probe(t, pg).node(9); ok {
				t.Fatal("a panicking batch left node 9 in the store")
			}
		})
	}
}

// TestLPGData_BatchAtomicVisibility proves a batch is one storage
// transaction: a snapshot taken while it runs sees none of its writes, its
// own writer view sees all of them, and after it commits a new read sees all
// of them while the old snapshot still sees none.
func TestLPGData_BatchAtomicVisibility(t *testing.T) {
	t.Parallel()
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			g, pg := e.open(t)
			var mid *lpg.Snapshot
			err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
				w := g.Writer(tx)
				for k := 1; k <= 3; k++ {
					if err := w.SetNodeLabel(k, "L"); err != nil {
						return err
					}
					if err := w.SetNodeProperty(k, "k", lpg.Int64Value(int64(k))); err != nil {
						return err
					}
				}
				if err := w.AddEdge(1, 2, 1); err != nil {
					return err
				}
				if err := w.SetEdgeProperty(1, 2, "e", lpg.Int64Value(9)); err != nil {
					return err
				}
				own := g.WriterViewOf(tx)
				if !own.HasNodeLabel(3, "L") || len(own.EdgeProperties(1, 2)) != 1 {
					t.Errorf("writer view misses its own writes: %v %v", own.NodeLabels(3), own.EdgeProperties(1, 2))
				}
				mid = g.BeginRead()
				if l := g.NodeLabelsAsOf(1, mid); l != nil {
					t.Errorf("a snapshot taken mid-batch sees label %v", l)
				}
				return nil
			})
			mustNil(t, "ApplyVersioned", err)
			defer g.EndRead(mid)
			if l := g.NodeLabelsAsOf(1, mid); l != nil {
				t.Errorf("the mid-batch snapshot sees %v after the commit", l)
			}
			p := probe(t, pg)
			for k := 1; k <= 3; k++ {
				if !p.hasLabel(k, "L") || !p.hasNodeProp(k, "k") {
					t.Errorf("store lacks the batch's writes on node %d", k)
				}
			}
			if m := g.EdgeProperties(1, 2); len(m) != 1 {
				t.Errorf("EdgeProperties after the batch = %v", m)
			}
		})
	}
}

// TestLPGData_ExplicitTxCommits proves BeginVersionedTx/EndVersionedTx is one
// storage transaction that publishes at End.
func TestLPGData_ExplicitTxCommits(t *testing.T) {
	t.Parallel()
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			g, pg := e.open(t)
			tx := g.BeginVersionedTx()
			mustNil(t, "Err", tx.Err())
			mustNil(t, "ApplyInVersionedTx", g.ApplyInVersionedTx(t.Context(), tx, func(tx lpg.WriteTx) error {
				return g.Writer(tx).SetNodeProperty(4, "p", lpg.Int64Value(1))
			}))
			if _, ok, _ := g.NodePropertyCtx(t.Context(), 4, "p"); ok {
				t.Error("an uncommitted explicit transaction is visible")
			}
			g.EndVersionedTx(tx)
			mustNil(t, "Err after End", tx.Err())
			if !probe(t, pg).hasNodeProp(4, "p") {
				t.Error("store lacks the committed explicit transaction's property")
			}
			if err := g.Writer(tx).SetNodeLabel(4, "X"); err == nil {
				t.Error("a write through an ended transaction was accepted")
			}
		})
	}
}

// TestLPGData_ParallelEdges proves a pair-addressed edge property write
// reaches every parallel relationship, and a by-handle one only its own.
func TestLPGData_ParallelEdges(t *testing.T) {
	t.Parallel()
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			g, pg := e.open(t)
			h1, err := g.AddEdgeH(1, 2, 1)
			mustNil(t, "AddEdgeH", err)
			h2, err := g.AddEdgeH(1, 2, 2)
			mustNil(t, "AddEdgeH", err)
			mustNil(t, "SetEdgeProperty", g.SetEdgeProperty(1, 2, "k", lpg.Int64Value(1)))
			mustNil(t, "SetEdgePropertyByHandle", g.SetEdgePropertyByHandle(1, 2, h2, "only", lpg.Int64Value(2)))
			if err := g.SetEdgePropertyByHandle(1, 2, h1+h2+1000, "x", lpg.Int64Value(1)); !errors.Is(err, lpg.ErrEdgeHandleNotFound) {
				t.Errorf("SetEdgePropertyByHandle(unknown) = %v, want ErrEdgeHandleNotFound", err)
			}
			p := probe(t, pg)
			if !p.hasRelProp(h1, "k") || !p.hasRelProp(h2, "k") {
				t.Error("SetEdgeProperty did not reach every parallel relationship")
			}
			if p.hasRelProp(h1, "only") || !p.hasRelProp(h2, "only") {
				t.Error("SetEdgePropertyByHandle wrote the wrong relationship")
			}
		})
	}
}

// TestLPGData_RelTypeRules proves the typed refusals: a relationship's type
// cannot change (ErrRelTypeImmutable), re-asserting it succeeds, and the
// CREATE-ordinal forms are unsupported (ErrBackendUnsupported). Nothing is
// written by a refusal.
func TestLPGData_RelTypeRules(t *testing.T) {
	t.Parallel()
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			g, _ := e.open(t)
			mustNil(t, "AddEdgeLabeled", g.AddEdgeLabeled(1, 2, 1, "R"))
			mustNil(t, "SetEdgeLabel(same)", g.SetEdgeLabel(1, 2, "R"))
			checks := []struct {
				name string
				err  error
				want error
			}{
				{"SetEdgeLabel", g.SetEdgeLabel(1, 2, "S"), lpg.ErrRelTypeImmutable},
				{"RemoveEdgeLabel", g.RemoveEdgeLabel(1, 2, "R"), lpg.ErrRelTypeImmutable},
				{"SetEdgeRelTypeAtSlotByID", second(g.SetEdgeRelTypeAtSlotByID(0, 1, 0, "S")), lpg.ErrRelTypeImmutable},
				{"AddEdgeRelTypeOverflowByID", second(g.AddEdgeRelTypeOverflowByID(0, 1, "S")), lpg.ErrRelTypeImmutable},
				{"SetEdgeLabelAt", g.SetEdgeLabelAt(1, 2, 1, "S"), lpg.ErrBackendUnsupported},
				{"SetEdgePropertyAt", g.SetEdgePropertyAt(1, 2, 1, "k", lpg.Int64Value(1)), lpg.ErrBackendUnsupported},
				{"RemoveEdgeInstance", g.RemoveEdgeInstance(1, 2, 1), lpg.ErrBackendUnsupported},
				{"AddEdgeHIfAbsent", second(g.AddEdgeHIfAbsent(1, 2, 1, 1<<40)), lpg.ErrBackendUnsupported},
			}
			for _, c := range checks {
				if !errors.Is(c.err, c.want) {
					t.Errorf("%s = %v, want %v", c.name, c.err, c.want)
				}
			}
			if l := g.EdgeLabels(1, 2); !slices.Equal(l, []string{"R"}) {
				t.Errorf("EdgeLabels = %v, want [R]", l)
			}
			mustCount(t, g, 2, 1)
		})
	}
}

// second returns the error of a (value, error) pair.
func second[T any](_ T, err error) error { return err }

// TestLPGData_ReadersAfterClose proves the readers' failure contract: after
// Close the Ctx readers return the store's error and the error-less readers
// return the empty result (lossy, D564).
func TestLPGData_ReadersAfterClose(t *testing.T) {
	t.Parallel()
	pg, err := paged.OpenInMemory(t.Context(), paged.Config[int, int64]{
		Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, smallPaged())
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	g := pg.LPG()
	mustNil(t, "SetNodeLabel", g.SetNodeLabel(1, "A"))
	closeGraph(t, g)
	if _, err := g.NodeLabelsCtx(context.Background(), 1); !errors.Is(err, paged.ErrClosed) {
		t.Errorf("NodeLabelsCtx after Close = %v, want ErrClosed", err)
	}
	if l := g.NodeLabels(1); l != nil {
		t.Errorf("NodeLabels after Close = %v, want nil", l)
	}
	if err := g.SetNodeLabel(1, "B"); !errors.Is(err, paged.ErrClosed) {
		t.Errorf("SetNodeLabel after Close = %v, want ErrClosed", err)
	}
}
