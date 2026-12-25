// Package lpgtest builds the graphs of the module's tests: an lpg.Graph over
// the paged engine's in-memory mode, failed on error and closed when the test
// ends.
//
// # Responsibility and boundaries
//
// It owns only test construction and teardown, and the read-side helpers
// tests share: the CSR projection of a graph and its node-id mapping. Graph semantics belong to
// graph/lpg; codecs to graph/codec. It is internal, so it adds no public API.
//
// # Concurrency
//
// The functions are safe to call from any goroutine; each returns a graph of
// its own, whose own contract is graph/lpg's.
package lpgtest

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// CloseTimeout bounds the Close each graph runs at the end of its test.
const CloseTimeout = 30 * time.Second

// PageCacheBytes is the page cache of a test graph whose lpg.Config leaves
// it zero (sprint 382 task 3532, decision D648): a test graph needs neither
// the engine's 64 MiB default nor, with the smallest WAL buffer
// (wal.MinBufferBytes, sprint comment 669), more than a few MiB of memory.
const PageCacheBytes int64 = 4 << 20

// New returns a graph over the paged engine's in-memory mode configured by
// cfg — the graph lpg.NewCtx(cfg, keys, weights) returns, but with a
// [PageCacheBytes] page cache when cfg.PageCacheBytes is zero and the
// smallest WAL buffer — failing tb on error, and registers its CloseCtx
// (bounded by [CloseTimeout]) with tb.Cleanup, so the engine's goroutines are
// gone before goleak checks.
func New[N comparable, W any](tb testing.TB, cfg lpg.Config, keys codec.Codec[N], weights codec.WeightCodec[W]) *lpg.Graph[N, W] {
	tb.Helper()
	if cfg.PageCacheBytes == 0 {
		cfg.PageCacheBytes = PageCacheBytes
	}
	ctx := context.Background()
	pg, err := paged.OpenInMemory[N, W](ctx, paged.Config[N, W]{Codec: keys, WeightCodec: weights, Weightless: cfg.Weightless},
		&paged.Options{
			PageCacheBytes:    cfg.PageCacheBytes,
			MemoryBudgetBytes: cfg.MemoryBudgetBytes,
			PageSize:          cfg.PageSize,
			EvictionReserve:   cfg.EvictionReserve,
			WALBufferBytes:    wal.MinBufferBytes,
		})
	if err != nil {
		tb.Fatalf("paged.OpenInMemory: %v", err)
	}
	g, err := lpg.NewWithBackend[N, W](pg)
	if err != nil {
		tb.Fatalf("lpg.NewWithBackend: %v", errors.Join(err, pg.Close(ctx)))
	}
	Own(tb, g)
	return g
}

// StringFloat64 returns a [string, float64] graph.
func StringFloat64(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	return New[string, float64](tb, lpg.Config{}, codec.String(), codec.Float64Weight())
}

// StringInt64 returns a [string, int64] graph.
func StringInt64(tb testing.TB) *lpg.Graph[string, int64] {
	tb.Helper()
	return New[string, int64](tb, lpg.Config{}, codec.String(), codec.Int64Weight())
}

// IntInt64 returns an [int, int64] graph.
func IntInt64(tb testing.TB) *lpg.Graph[int, int64] {
	tb.Helper()
	return New[int, int64](tb, lpg.Config{}, codec.Int(), codec.Int64Weight())
}

// Int64Int64 returns an [int64, int64] graph.
func Int64Int64(tb testing.TB) *lpg.Graph[int64, int64] {
	tb.Helper()
	return New[int64, int64](tb, lpg.Config{}, codec.Int64(), codec.Int64Weight())
}

// Int64Float64 returns an [int64, float64] graph.
func Int64Float64(tb testing.TB) *lpg.Graph[int64, float64] {
	tb.Helper()
	return New[int64, float64](tb, lpg.Config{}, codec.Int64(), codec.Float64Weight())
}

// StringWeightless returns a weightless [string, struct{}] graph.
func StringWeightless(tb testing.TB) *lpg.Graph[string, struct{}] {
	tb.Helper()
	return New[string, struct{}](tb, lpg.Config{Weightless: true}, codec.String(), nil)
}

// Own registers g's CloseCtx (bounded by [CloseTimeout]) with tb.Cleanup, for
// a graph built elsewhere (a shape generator, a reader). A nil g is ignored, so
// it may be called before the constructor's error is checked. The registered
// cleanup drops its reference to g once it has run (see cleanupDropping).
func Own[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) {
	tb.Helper()
	if g == nil {
		return
	}
	cleanupDropping(tb, g, func(g *lpg.Graph[N, W]) {
		ctx, cancel := context.WithTimeout(context.Background(), CloseTimeout)
		defer cancel()
		if err := g.CloseCtx(ctx); err != nil {
			tb.Errorf("lpg.Graph.CloseCtx: %v", err)
		}
	})
}

// cleanupDropping registers fn(v) with tb.Cleanup without the registered
// function keeping v reachable once it has run. The testing package keeps a
// finished parallel subtest, and the backing array of its cleanup list, until
// the parent test ends; a cleanup that captured v directly kept every closed
// graph of a parent's subtests (and its WAL buffer) in the heap until then —
// 4 GB of closed stores in internal/shapegen (sprint 382 task 3532).
func cleanupDropping[T any](tb testing.TB, v *T, fn func(*T)) {
	h := &v
	tb.Cleanup(func() {
		x := *h
		*h = nil
		fn(x)
		ForgetCleanups(tb)
	})
}

// ForgetCleanups is the last call of a cleanup that closes a store: it lets go of the
// store the functions registered with tb.Cleanup hold, this one and up to seven
// registered after it, which have run before it and commonly hold an engine.
//
// The testing package keeps a finished parallel test until its parent ends, for a
// top-level one until the package ends, and the backing array of its cleanup list with
// every function it held. Registering functions that do nothing writes over them. Forty
// closed graphs held 154 MB without it and 2 MB with it (rmp #3623).
func ForgetCleanups(tb testing.TB) {
	for range 8 {
		tb.Cleanup(func() {})
	}
}

// Projection is a graph's CSR projection at one snapshot together with the
// user keys of its nodes at that snapshot: the replacement, in tests, of the
// old engine's adjacency list and key mapper. The CSR's vertex index is the
// store node id.
//
// A Projection is immutable and safe for concurrent use.
type Projection[N comparable, W any] struct {
	// CSR is the projection (storecsr.Build, no filter).
	CSR     *csr.CSR[W]
	keys    []N
	present []bool
	ids     map[N]graph.NodeID
}

// Project returns g's [Projection] at its newest committed state: the CSR
// (released in tb.Cleanup) and the node keys, both read at one snapshot. It
// fails tb when g's backend is not the paged engine or a read fails.
func Project[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) *Projection[N, W] {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[N, W])
	if !ok {
		tb.Fatalf("lpgtest.Project: backend %T is not the paged engine", g.Backend())
	}
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[N, W])
	if !ok {
		tb.Fatalf("lpgtest.Project: PagedView %T", pg.PagedView(snap))
	}
	p := &Projection[N, W]{CSR: buildCSR(tb, pg, v, snap), ids: map[N]graph.NodeID{}}
	ctx := context.Background()
	for id, k := range v.Nodes(ctx) {
		for uint64(len(p.keys)) <= uint64(id) {
			var zero N
			p.keys = append(p.keys, zero)
			p.present = append(p.present, false)
		}
		p.keys[id], p.present[id] = k, true
		p.ids[k] = id
	}
	if err := v.Err(); err != nil {
		tb.Fatalf("lpgtest.Project: Nodes: %v", err)
	}
	return p
}

// Lookup returns the node id of the node keyed n.
func (p *Projection[N, W]) Lookup(n N) (graph.NodeID, bool) {
	id, ok := p.ids[n]
	return id, ok
}

// Resolve returns the user key of node id.
func (p *Projection[N, W]) Resolve(id graph.NodeID) (N, bool) {
	if uint64(id) >= uint64(len(p.keys)) || !p.present[id] {
		var zero N
		return zero, false
	}
	return p.keys[id], true
}

// Len returns the number of keyed nodes.
func (p *Projection[N, W]) Len() int { return len(p.ids) }

// Walk calls fn with every keyed node, in ascending id order, until fn
// returns false.
func (p *Projection[N, W]) Walk(fn func(id graph.NodeID, n N) bool) {
	for i, ok := range p.present {
		if ok && !fn(graph.NodeID(i), p.keys[i]) {
			return
		}
	}
}

// Order returns the number of keyed nodes.
func (p *Projection[N, W]) Order() uint64 { return uint64(len(p.ids)) }

// Size returns the number of relationships between keyed nodes (the CSR's
// arcs; parallel relationships count separately).
func (p *Projection[N, W]) Size() uint64 { return p.CSR.Size() }

// Neighbours returns an iterator over the out-neighbours of the node keyed
// n and each connecting relationship's weight, one pair per relationship, in
// the CSR's run order; it yields nothing when n is unknown.
func (p *Projection[N, W]) Neighbours(n N) iter.Seq2[N, W] {
	return func(yield func(N, W) bool) {
		id, ok := p.ids[n]
		if !ok {
			return
		}
		for dst, w := range p.CSR.NeighboursByID(id) {
			if k, ok := p.Resolve(dst); ok && !yield(k, w) {
				return
			}
		}
	}
}

// HasEdge reports whether a relationship from the node keyed src to the node
// keyed dst exists.
func (p *Projection[N, W]) HasEdge(src, dst N) bool {
	s, ok := p.ids[src]
	if !ok {
		return false
	}
	d, ok := p.ids[dst]
	if !ok {
		return false
	}
	for x := range p.CSR.NeighboursByID(s) {
		if x == d {
			return true
		}
	}
	return false
}

// CSR projects g, at its newest committed state, into an immutable CSR
// through storecsr.Build: node ids are the store's ([graph.View.Nodes] and
// [NodeID] give them), weights are decoded with the graph's own weight codec
// (none for a weightless graph). The CSR's memory is charged to an unlimited
// account of its own and released in tb.Cleanup. It fails tb when g's backend
// is not the paged engine or the build fails.
func CSR[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) *csr.CSR[W] {
	tb.Helper()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	return CSRAt(tb, g, snap)
}

// CSRAt is [CSR] at snap, a snapshot of g's [lpg.Graph.BeginRead] that the
// caller holds for the duration of the call.
func CSRAt[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W], snap *lpg.Snapshot) *csr.CSR[W] {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[N, W])
	if !ok {
		tb.Fatalf("lpgtest.CSRAt: backend %T is not the paged engine", g.Backend())
	}
	v, ok := pg.PagedView(snap).(*paged.ReadView[N, W])
	if !ok {
		tb.Fatalf("lpgtest.CSRAt: PagedView %T", pg.PagedView(snap))
	}
	return buildCSR(tb, pg, v, snap)
}

// buildCSR builds the CSR of pg at snap (whose view is v), released in
// tb.Cleanup.
func buildCSR[N comparable, W any](tb testing.TB, pg *paged.Graph[N, W], v *paged.ReadView[N, W], snap *lpg.Snapshot) *csr.CSR[W] {
	tb.Helper()
	src := storecsr.Source[W]{
		Kernel:   pg.Kernel(),
		Snapshot: v.PagedSnapshot(),
		Revoked:  func() bool { return pg.CheckSnapshot(snap) != nil },
	}
	if wc := pg.WeightCodec(); wc != nil {
		src.Decode = func(enc []byte) (W, error) {
			w, _, err := wc.Decode(enc)
			return w, err
		}
	}
	budget, err := memtrack.NewBudget(0, 0)
	if err != nil {
		tb.Fatalf("lpgtest: memtrack.NewBudget: %v", err)
	}
	acct, err := budget.Account("csr-projection")
	if err != nil {
		tb.Fatalf("lpgtest: memtrack account: %v", err)
	}
	c, err := storecsr.Build(context.Background(), src, storecsr.Filter{}, acct)
	if err != nil {
		tb.Fatalf("lpgtest: storecsr.Build: %v", err)
	}
	cleanupDropping(tb, c, func(c *csr.CSR[W]) { c.Release() })
	return c
}

// NodeID returns the store node id of the node keyed n at g's newest
// committed state, failing tb when n is unknown or the read fails.
func NodeID[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W], n N) graph.NodeID {
	tb.Helper()
	id, ok, err := nodeID(g, n)
	if err != nil {
		tb.Fatalf("lpgtest.NodeID(%v): %v", n, err)
	}
	if !ok {
		tb.Fatalf("lpgtest.NodeID(%v): no such node", n)
	}
	return id
}

// nodeID resolves n through the graph's backend reader.
func nodeID[N comparable, W any](g *lpg.Graph[N, W], n N) (graph.NodeID, bool, error) {
	bd, ok := g.Backend().(lpg.BackendData[N, W])
	if !ok {
		return 0, false, lpg.ErrBackendUnsupported
	}
	var (
		id    graph.NodeID
		found bool
	)
	err := bd.ReadData(context.Background(), nil, func(r lpg.BackendReader[N]) error {
		var err error
		id, found, err = r.NodeIDOf(context.Background(), n)
		return err
	})
	return id, found, err
}

// ToAdjList copies g, read at its newest committed state, into a new
// adjlist.AdjList: every keyed node in ascending node-id order, then every
// relationship with its weight, per source in that order and in the view's
// neighbour order. It is for the tests of the adjacency-list and CSR builders,
// which build their input from a shape generator's graph. It fails tb when a
// read or an insertion fails.
func ToAdjList[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) *adjlist.AdjList[N, W] {
	tb.Helper()
	ctx := context.Background()
	v, err := g.View(ctx)
	if err != nil {
		tb.Fatalf("lpgtest.ToAdjList: View: %v", err)
	}
	defer v.Close()
	a := adjlist.New[N, W](adjlist.Config{})
	for _, n := range v.Nodes(ctx) {
		if err := a.AddNode(n); err != nil {
			tb.Fatalf("lpgtest.ToAdjList: AddNode(%v): %v", n, err)
		}
	}
	for _, n := range v.Nodes(ctx) {
		for dst, w := range v.Neighbours(ctx, n) {
			if err := a.AddEdge(n, dst, w); err != nil {
				tb.Fatalf("lpgtest.ToAdjList: AddEdge(%v, %v): %v", n, dst, err)
			}
		}
	}
	if err := v.Err(); err != nil {
		tb.Fatalf("lpgtest.ToAdjList: read: %v", err)
	}
	return a
}

// Close closes g now, bounded by [CloseTimeout], reporting a failure through
// r (a testing.TB or a rapid.T): for a graph that must not outlive one
// iteration of a loop or of a property check, where tb.Cleanup would keep
// every iteration's graph open until the test ends. A nil g is ignored.
func Close[N comparable, W any](r interface {
	Errorf(format string, args ...any)
}, g *lpg.Graph[N, W]) {
	if g == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), CloseTimeout)
	defer cancel()
	if err := g.CloseCtx(ctx); err != nil {
		r.Errorf("lpg.Graph.CloseCtx: %v", err)
	}
}

// Order returns g's node count at its newest committed state, failing tb on
// a read error.
func Order[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) uint64 {
	tb.Helper()
	n, err := g.Order(context.Background())
	if err != nil {
		tb.Fatalf("lpg.Graph.Order: %v", err)
	}
	return n
}

// Size returns g's relationship count at its newest committed state, failing
// tb on a read error.
func Size[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) uint64 {
	tb.Helper()
	n, err := g.Size(context.Background())
	if err != nil {
		tb.Fatalf("lpg.Graph.Size: %v", err)
	}
	return n
}

// HasEdge reports whether g has a relationship from src to dst at its newest
// committed state, failing tb on a read error.
func HasEdge[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W], src, dst N) bool {
	tb.Helper()
	ok, err := g.HasEdge(context.Background(), src, dst)
	if err != nil {
		tb.Fatalf("lpg.Graph.HasEdge: %v", err)
	}
	return ok
}

// DetachDelete deletes the node keyed n and every relationship incident to it
// in one transaction of g's paged engine (paged.Tx.DetachDeleteNode), failing
// tb on error; a node that does not exist is a no-op. lpg.Graph.RemoveNode
// refuses a node that still has relationships, so a test that removes a
// connected node uses this.
func DetachDelete[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W], n N) {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[N, W])
	if !ok {
		tb.Fatalf("lpgtest.DetachDelete: backend %T is not the paged engine", g.Backend())
	}
	ctx := context.Background()
	err := pg.Update(ctx, func(tx *paged.Tx[N, W]) error {
		id, found, err := tx.NodeID(ctx, n)
		if err != nil || !found {
			return err
		}
		return tx.DetachDeleteNode(ctx, id)
	})
	if err != nil {
		tb.Fatalf("lpgtest.DetachDelete(%v): %v", n, err)
	}
}
