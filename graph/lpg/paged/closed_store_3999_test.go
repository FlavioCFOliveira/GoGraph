package paged_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// store3999 returns an in-memory graph of n nodes, and its paged engine.
func store3999(t *testing.T, n int) (*lpg.Graph[string, int64], *paged.Graph[string, int64]) {
	t.Helper()
	pg, err := paged.OpenInMemory(t.Context(), paged.Config[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	g, err := lpg.NewWithBackend[string, int64](pg)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
		w := g.Writer(tx)
		for i := range n {
			a, b := key3999(i), key3999((i*7+1)%n)
			if err := errors.Join(w.AddEdgeLabeledWithProperty(a, b, int64(i), "R", "w", lpg.Int64Value(int64(i))),
				w.SetNodeProperty(a, "p", lpg.StringValue(a)), w.SetNodeLabel(a, "L")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return g, pg
}

func key3999(i int) string { return string(rune('a'+i%26)) + string(rune('a'+i/26)) }

// closeNow3999 releases the store of pg under whatever still reads it.
func closeNow3999(t *testing.T, pg *paged.Graph[string, int64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := pg.Close(ctx); !errors.Is(err, paged.ErrTransactionsRemain) {
		t.Fatalf("Close under open readers: %v", err)
	}
}

// TestReadsAfterClose_3999: every read of the graph API, through a view, a snapshot and a
// transaction that were open when the store closed and through the graph itself, fails
// with an error that matches lpg.ErrClosed, and keeps the error of the layer below.
func TestReadsAfterClose_3999(t *testing.T) {
	testfw.Begin(t)
	g, pg := store3999(t, 60)
	ctx := t.Context()
	view, err := pg.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rv := view.(*paged.ReadView[string, int64])
	id, ok, err := rv.NodeIDOf(ctx, "aa")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wtx, err := pg.BeginWrite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap := g.BeginRead()
	pattern, err := query.NewStore(pg).Match(ctx)
	if err != nil {
		t.Fatal(err)
	}
	src, err := search.NewCursorSource(search.CursorConfig[int64]{Kernel: pg.Kernel(), Snapshot: rv.Snapshot()})
	if err != nil {
		t.Fatal(err)
	}
	closeNow3999(t, pg)

	reader := func(r paged.BackendReader[string]) map[string]func() error {
		return map[string]func() error{
			"NodeIDOf":          func() error { _, _, err := r.NodeIDOf(ctx, "aa"); return err },
			"NodeLabelsOf":      func() error { _, err := r.NodeLabelsOf(ctx, id); return err },
			"NodePropertiesOf":  func() error { _, err := r.NodePropertiesOf(ctx, id); return err },
			"NodePropertyOf":    func() error { _, _, err := r.NodePropertyOf(ctx, id, "p"); return err },
			"RelsBetween":       func() error { _, err := r.RelsBetween(ctx, id, id); return err },
			"RelsFrom":          func() error { _, err := r.RelsFrom(ctx, id); return err },
			"RelsTo":            func() error { _, err := r.RelsTo(ctx, id); return err },
			"NodeKeyOf":         func() error { _, _, err := r.NodeKeyOf(ctx, id); return err },
			"NodeExists":        func() error { _, err := r.NodeExists(ctx, id); return err },
			"RelPropertiesOf":   func() error { _, err := r.RelPropertiesOf(ctx, 1); return err },
			"LabelsInUse":       func() error { _, err := r.LabelsInUse(ctx); return err },
			"PropertyKeysInUse": func() error { _, err := r.PropertyKeysInUse(ctx); return err },
		}
	}
	ops := map[string]func() error{
		"View.HasEdge":       func() error { _, err := view.HasEdge(ctx, "aa", "ba"); return err },
		"View.Nodes":         func() error { return drainView3999(view, func() { drain2(view.Nodes(ctx)) }) },
		"View.Neighbours":    func() error { return drainView3999(view, func() { drain2(view.Neighbours(ctx, "aa")) }) },
		"Tx.NodeID":          func() error { _, _, err := tx.NodeID(ctx, "aa"); return err },
		"Tx.NodeKey":         func() error { _, _, err := tx.NodeKey(ctx, uint64(id)); return err },
		"Tx.SetNodeProperty": func() error { return tx.SetNodeProperty(ctx, uint64(id), "p", lpg.Int64Value(1)) },
		"Graph.View":         func() error { _, err := pg.View(ctx); return err },
		"Graph.Order":        func() error { _, err := pg.Order(ctx); return err },
		"Graph.Size":         func() error { _, err := pg.Size(ctx); return err },
		"Graph.HasEdge":      func() error { _, err := pg.HasEdge(ctx, "aa", "ba"); return err },
		"Graph.Begin":        func() error { _, err := pg.Begin(ctx); return err },
		"NodeLabelsCtx":      func() error { _, err := g.NodeLabelsCtx(ctx, "aa"); return err },
		"NodePropertiesCtx":  func() error { _, err := g.NodePropertiesCtx(ctx, "aa"); return err },
		"NodePropertyCtx":    func() error { _, _, err := g.NodePropertyCtx(ctx, "aa", "p"); return err },
		"EdgePropertiesCtx":  func() error { _, err := g.EdgePropertiesCtx(ctx, "aa", "ba"); return err },
		"EdgePropertyCtx":    func() error { _, _, err := g.EdgePropertyCtx(ctx, "aa", "ba", "w"); return err },
		"StorePattern":       func() error { pattern.Vertex(ctx, query.WithLabel[string, int64]("L")); return pattern.Err() },
		"StoreEngine.Match":  func() error { _, err := query.NewStore(pg).Match(ctx); return err },
		"CursorSource.Has":   func() error { _, err := src.Has(ctx, id); return err },
		"CursorSource.Out":   func() error { src.Out(ctx, id)(func(search.Arc[int64]) bool { return true }); return src.Err() },
		"storecsr.Build":     func() error { return build3999(ctx, pg, rv) },
		"ImportStore": func() error {
			_, err := csv.ImportStore(ctx, bytes.NewBufferString("x,y\n"), pg, csv.DefaultOptions())
			return err
		},
		"jsonl.WriteStoreCtx": func() error { _, err := jsonl.WriteStoreCtx(ctx, io.Discard, pg); return err },
	}
	for name, op := range reader(rv) {
		ops["ReadView."+name] = op
	}
	for name, op := range reader(wtx) {
		ops["BackendTx."+name] = op
	}
	if err := pg.ReadData(ctx, snap, func(r paged.BackendReader[string]) error {
		for name, op := range reader(r) {
			ops["Snapshot."+name] = op
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	caused := 0
	for name, op := range ops {
		err := op()
		if !errors.Is(err, lpg.ErrClosed) {
			t.Errorf("%s: %v, want an error matching lpg.ErrClosed", name, err)
		}
		if errors.Is(err, pagecache.ErrClosed) {
			caused++
		}
	}
	if caused == 0 {
		t.Error("no error keeps pagecache.ErrClosed in its chain")
	}
	pattern.Close()
	src.Close()
	view.Close()
	g.EndRead(snap)
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, lpg.ErrClosed) {
		t.Errorf("Rollback: %v", err)
	}
	if err := wtx.Rollback(ctx); err != nil && !errors.Is(err, lpg.ErrClosed) {
		t.Errorf("Rollback: %v", err)
	}
}

func drain2[A, B any](seq func(func(A, B) bool)) { seq(func(A, B) bool { return true }) }

func drainView3999(v graph.View[string, int64], read func()) error {
	read()
	return v.Err()
}

func build3999(ctx context.Context, pg *paged.Graph[string, int64], rv *paged.ReadView[string, int64]) error {
	budget, err := memtrack.NewBudget(0, 0)
	if err != nil {
		return err
	}
	acct, err := budget.Account("test")
	if err != nil {
		return err
	}
	_, err = storecsr.Build(ctx, storecsr.Source[int64]{Kernel: pg.Kernel(), Snapshot: rv.Snapshot()}, storecsr.Filter{}, acct)
	return err
}

// closingWriter3999 closes the store at the first byte an export writes.
type closingWriter3999 struct{ close func() }

func (w *closingWriter3999) Write(p []byte) (int, error) {
	if w.close != nil {
		w.close()
		w.close = nil
	}
	return len(p), nil
}

// TestExportWhenStoreCloses_3999: an export whose store closes under it ends with an
// error that matches lpg.ErrClosed.
func TestExportWhenStoreCloses_3999(t *testing.T) {
	testfw.Begin(t)
	for name, export := range map[string]func(io.Writer, *paged.Graph[string, int64]) error{
		"csv": func(w io.Writer, g *paged.Graph[string, int64]) error {
			_, err := csv.WriteStore(w, g, csv.Options{AllowLoss: true})
			return err
		},
		"jsonl": func(w io.Writer, g *paged.Graph[string, int64]) error {
			_, err := jsonl.WriteStoreWithProps(w, g)
			return err
		},
		"dot": func(w io.Writer, g *paged.Graph[string, int64]) error {
			return dot.WriteStore(w, g, dot.Options{AllowLoss: true})
		},
		"graphml": graphml.WriteStoreWithProps,
	} {
		_, pg := store3999(t, 5000) // more text than an export buffers
		err := export(&closingWriter3999{close: func() { closeNow3999(t, pg) }}, pg)
		if !errors.Is(err, lpg.ErrClosed) {
			t.Errorf("%s: %v, want an error matching lpg.ErrClosed", name, err)
		}
	}
}

// TestClosedAfterStop_3999: a store that stopped and was then closed reports both states.
func TestClosedAfterStop_3999(t *testing.T) {
	testfw.Begin(t)
	dir := seedStore(t, 8)
	o, ffs := openFaulty(t, dir)
	pg, ctx := o.Paged(), t.Context()
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		_, err := tx.CreateNode(ctx, []string{"Dirty"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ffs.armWrite(true)
	_ = pg.Components().Checkpoint.RunOnce(ctx) // its write-back stops the store
	ffs.armWrite(false)
	if _, err := pg.Order(ctx); !errors.Is(err, lpg.ErrStoreUnavailable) || errors.Is(err, lpg.ErrClosed) {
		t.Errorf("Order on a stopped store: %v", err)
	}
	_ = closeOpened(t, o) // it reports the failure
	if _, err := pg.Order(ctx); !errors.Is(err, lpg.ErrStoreUnavailable) || !errors.Is(err, lpg.ErrClosed) {
		t.Errorf("Order on a stopped and closed store: %v, want both states", err)
	}
}
