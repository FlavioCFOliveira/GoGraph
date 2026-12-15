package pagedcommit_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

type (
	pGraph = paged.Graph[string, int64]
	pOp    = txn.Op[string, int64]
	pStore = txn.Store[string, int64]
)

// env is one open in-memory paged store with its backend and txn.Store.
type env struct {
	g  *pGraph
	lg *lpg.Graph[string, int64]
	b  *pagedcommit.Backend[string, int64]
	s  *pStore
}

// pagedOptions keeps a test store small and its checkpointer idle.
func pagedOptions() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            16,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
	}
}

func storeOptions() txn.Options[string, int64] {
	return txn.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
}

// openEnv opens the in-memory mode of the paged engine (a no-sync store in a
// temporary directory under TMPDIR) and closes it at cleanup.
func openEnv(t *testing.T) *env {
	t.Helper()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, pagedOptions())
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() { closeGraph(t, g) })
	return newEnv(t, g)
}

// newEnv wires a backend and a txn.Store over g.
func newEnv(t *testing.T, g *pGraph) *env {
	t.Helper()
	b, err := pagedcommit.New(g)
	if err != nil {
		t.Fatalf("pagedcommit.New: %v", err)
	}
	lg, err := lpg.NewWithBackend[string, int64](g)
	if err != nil {
		t.Fatalf("lpg.NewWithBackend: %v", err)
	}
	s, err := pagedcommit.NewStore(lg, storeOptions(), 0)
	if err != nil {
		t.Fatalf("pagedcommit.NewStore: %v", err)
	}
	return &env{g: g, lg: lg, b: b, s: s}
}

func closeGraph(t *testing.T, g *pGraph) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		t.Errorf("paged.Graph.Close: %v", err)
	}
}

// commitOps commits ops through the backend and fails the test on error.
func (e *env) commitOps(t *testing.T, ops ...pOp) {
	t.Helper()
	if err := e.b.CommitOps(t.Context(), ops); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}
}

// ---- op constructors --------------------------------------------------------

func opAddNode(k string) pOp { return pOp{Kind: txn.OpAddNode, Src: k} }
func opLabel(k, l string) pOp {
	return pOp{Kind: txn.OpSetNodeLabel, Src: k, Label: l}
}
func opUnlabel(k, l string) pOp {
	return pOp{Kind: txn.OpRemoveNodeLabel, Src: k, Label: l}
}
func opProp(k, key string, v int64) pOp {
	return pOp{Kind: txn.OpSetNodeProperty, Src: k, Key: key, Value: lpg.Int64Value(v)}
}
func opDelProp(k, key string) pOp {
	return pOp{Kind: txn.OpDelNodeProperty, Src: k, Key: key}
}
func opRemoveNode(k string) pOp { return pOp{Kind: txn.OpRemoveNode, Src: k} }
func opEdge(s, d string, w int64) pOp {
	return pOp{Kind: txn.OpAddEdgeWeighted, Src: s, Dst: d, Weight: w}
}
func opEdgeH(s, d string, w int64, h uint64) pOp {
	return pOp{Kind: txn.OpAddEdgeH, Src: s, Dst: d, Weight: w, Handle: h}
}
func opEdgeLabel(s, d, l string) pOp {
	return pOp{Kind: txn.OpSetEdgeLabel, Src: s, Dst: d, Label: l}
}
func opEdgeLabelH(s, d string, h uint64, l string) pOp {
	return pOp{Kind: txn.OpSetEdgeLabelByHandle, Src: s, Dst: d, Handle: h, Label: l}
}
func opEdgeProp(s, d, key string, v int64) pOp {
	return pOp{Kind: txn.OpSetEdgeProperty, Src: s, Dst: d, Key: key, Value: lpg.Int64Value(v)}
}
func opEdgePropH(s, d string, h uint64, key string, v int64) pOp {
	return pOp{Kind: txn.OpSetEdgePropertyByHandle, Src: s, Dst: d, Handle: h, Key: key, Value: lpg.Int64Value(v)}
}
func opDelEdgePropH(s, d string, h uint64, key string) pOp {
	return pOp{Kind: txn.OpDelEdgePropertyByHandle, Src: s, Dst: d, Handle: h, Key: key}
}
func opDelEdgeProp(s, d, key string) pOp {
	return pOp{Kind: txn.OpDelEdgeProperty, Src: s, Dst: d, Key: key}
}
func opRemoveEdge(s, d string) pOp { return pOp{Kind: txn.OpRemoveEdge, Src: s, Dst: d} }
func opRemoveEdgeH(s, d string, h uint64) pOp {
	return pOp{Kind: txn.OpRemoveEdgeByHandle, Src: s, Dst: d, Handle: h}
}

// ---- reading the committed state --------------------------------------------

// state is the committed graph a new transaction of a paged graph sees,
// rendered canonically, with the totals the count store must agree with.
type state struct {
	lines    []string
	nodes    int64
	rels     int64
	byLabel  map[string]int64
	byType   map[string]int64
	relIDs   map[string][]uint64 // "src->dst" → relationship ids
	nodeIDs  map[string]uint64
	maxRelID uint64
}

// readState scans every node and relationship visible to a new transaction.
func readState(t *testing.T, g *pGraph) *state {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() {
		if err := tx.Rollback(context.Background()); err != nil {
			t.Errorf("rollback of the reading transaction: %v", err)
		}
	}()
	snap := tx.Snapshot()
	k := g.Kernel()
	name := func(kind record.TokenKind, id uint32) string {
		n, ok, err := g.Tokens().Resolve(ctx, kind, id)
		if err != nil || !ok {
			t.Fatalf("resolve token %v %d: %v (found %v)", kind, id, err, ok)
		}
		return n
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	props := func() string {
		p := map[string]lpg.PropertyValue{}
		for pc.Next() {
			v, err := pc.Value()
			if err != nil {
				t.Fatalf("property value: %v", err)
			}
			p[name(record.TokenPropKey, pc.Key())] = v
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		return fmtProps(p)
	}
	keyOf := func(id uint64) string {
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		return key
	}
	st := &state{byLabel: map[string]int64{}, byType: map[string]int64{}, relIDs: map[string][]uint64{}, nodeIDs: map[string]uint64{}}
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		ids, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of node %d: %v", nc.ID(), err)
		}
		labels := make([]string, 0, len(ids))
		for _, l := range ids {
			n := name(record.TokenLabel, l)
			labels = append(labels, n)
			st.byLabel[n]++
		}
		slices.Sort(labels)
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of node %d: %v", nc.ID(), err)
		}
		key := keyOf(nc.ID())
		st.nodeIDs[key] = nc.ID()
		st.lines = append(st.lines, fmt.Sprintf("N %s %v %s", key, labels, props()))
		st.nodes++
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	rc := k.RelCursor()
	defer rc.Close()
	wc := txn.NewInt64WeightCodec()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		var w int64
		if wb := rc.Weight(); len(wb) > 0 {
			if w, _, err = wc.Decode(wb); err != nil {
				t.Fatalf("weight of rel %d: %v", rc.ID(), err)
			}
		}
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties of rel %d: %v", rc.ID(), err)
		}
		src, dst, typ := keyOf(rc.Source()), keyOf(rc.Target()), name(record.TokenRelType, rc.Type())
		st.lines = append(st.lines, fmt.Sprintf("R %s-[%s]->%s w=%d %s", src, typ, dst, w, props()))
		st.relIDs[src+"->"+dst] = append(st.relIDs[src+"->"+dst], rc.ID())
		st.byType[typ]++
		st.rels++
		st.maxRelID = max(st.maxRelID, rc.ID())
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}
	slices.Sort(st.lines)
	return st
}

// checkCounts asserts the count store agrees with st at a new snapshot: the
// node and relationship totals (graph.GraphV2 Order/Size), and the per-label
// and per-type counters.
func checkCounts(t *testing.T, g *pGraph, st *state) {
	t.Helper()
	ctx := t.Context()
	order, err := g.Order(ctx)
	if err != nil {
		t.Fatalf("Order: %v", err)
	}
	size, err := g.Size(ctx)
	if err != nil {
		t.Fatalf("Size: %v", err)
	}
	if int64(order) != st.nodes || int64(size) != st.rels {
		t.Fatalf("Order/Size = %d/%d, want %d/%d (scan)", order, size, st.nodes, st.rels)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // a read-only transaction
	cc := g.Kernel().Counts(tx.Snapshot(), nil)
	check := func(what string, got int64, ok bool, err error, want int64) {
		t.Helper()
		if err != nil {
			t.Fatalf("count %s: %v", what, err)
		}
		if !ok {
			t.Fatalf("count %s: not exact in the count store", what)
		}
		if got != want {
			t.Fatalf("count %s = %d, want %d (scan)", what, got, want)
		}
	}
	n, ok, err := cc.Nodes(ctx, count.AnyLabel)
	check("nodes", n, ok, err, st.nodes)
	r, ok, err := cc.Relationships(ctx, count.AnyLabel, count.AnyType, count.AnyLabel)
	check("relationships", r, ok, err, st.rels)
	for _, l := range slices.Sorted(maps.Keys(st.byLabel)) {
		tok, found, err := g.Tokens().Lookup(ctx, record.TokenLabel, l)
		if err != nil || !found {
			t.Fatalf("label token %q: %v (found %v)", l, err, found)
		}
		n, ok, err := cc.Nodes(ctx, tok)
		check("label "+l, n, ok, err, st.byLabel[l])
	}
	for _, ty := range slices.Sorted(maps.Keys(st.byType)) {
		tok, found, err := g.Tokens().Lookup(ctx, record.TokenRelType, ty)
		if err != nil || !found {
			t.Fatalf("type token %q: %v (found %v)", ty, err, found)
		}
		n, ok, err := cc.Relationships(ctx, count.AnyLabel, tok, count.AnyLabel)
		check("type "+ty, n, ok, err, st.byType[ty])
	}
}

// sameLines fails the test when got differs from want.
func sameLines(t *testing.T, what string, want, got []string) {
	t.Helper()
	if slices.Equal(want, got) {
		return
	}
	var b strings.Builder
	for _, l := range want {
		if !slices.Contains(got, l) {
			fmt.Fprintf(&b, "  missing: %s\n", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(want, l) {
			fmt.Fprintf(&b, "  extra:   %s\n", l)
		}
	}
	t.Fatalf("%s: graph differs:\n%s", what, b.String())
}

// fmtProps renders a property map canonically (sorted keys).
func fmtProps(p map[string]lpg.PropertyValue) string {
	keys := slices.Sorted(maps.Keys(p))
	parts := make([]string, len(keys))
	for i, k := range keys {
		v := p[k]
		if iv, ok := v.Int64(); ok {
			parts[i] = fmt.Sprintf("%s=i%d", k, iv)
		} else if sv, ok := v.String(); ok {
			parts[i] = fmt.Sprintf("%s=s%q", k, sv)
		} else {
			parts[i] = fmt.Sprintf("%s=?%d", k, v.Kind())
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// countdownCtx is a context whose Err reports context.Canceled from its n-th
// call on: it cancels a commit at a chosen point of its apply, the same
// point on every run, which a timer cannot.
type countdownCtx struct {
	context.Context //nolint:containedctx // a context wrapper: it is the context the commit receives
	left            atomic.Int64
	done            chan struct{}
	once            atomic.Bool
}

func newCountdownCtx(parent context.Context, n int64) *countdownCtx {
	c := &countdownCtx{Context: parent, done: make(chan struct{})}
	c.left.Store(n)
	return c
}

func (c *countdownCtx) Err() error {
	if c.left.Add(-1) >= 0 {
		return c.Context.Err()
	}
	if c.once.CompareAndSwap(false, true) {
		close(c.done)
	}
	return context.Canceled
}

func (c *countdownCtx) Done() <-chan struct{} { return c.done }

// fired reports whether the countdown reached zero.
func (c *countdownCtx) fired() bool { return c.once.Load() }

// hookCtx is a context that runs hook once, synchronously, on the n-th call
// of Err: it places another goroutine's work at a fixed point of a commit.
type hookCtx struct {
	context.Context //nolint:containedctx // a context wrapper: it is the context the commit receives
	calls           atomic.Int64
	n               int64
	hook            func()
	fired           atomic.Bool
}

func newHookCtx(parent context.Context, n int64, hook func()) *hookCtx {
	return &hookCtx{Context: parent, n: n, hook: hook}
}

func (c *hookCtx) Err() error {
	if c.calls.Add(1) == c.n && c.fired.CompareAndSwap(false, true) {
		c.hook()
	}
	return c.Context.Err()
}
