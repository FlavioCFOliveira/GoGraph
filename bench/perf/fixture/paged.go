package fixture

// paged.go — empty graphs on the paged engine for benchmarks that seed
// their own data (sprint 382 tasks 3484 and 3505). A benchmark that built
// lpg.New before builds one of these instead: the paged engine's in-memory
// mode (paged.OpenInMemory, D3a), a store in a private temporary directory
// under TMPDIR (the RAM drive in a test run), run without fsync, started, and
// deleted at Close. Its lpg.Graph routes the graph.GraphV2 surface, the
// snapshot lifecycle and the Cypher engine's reads and writes to the store
// (graph/lpg backend hook), so what a benchmark measures through it is the
// paged engine.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// closeTimeout bounds the Close a test helper registers.
const closeTimeout = 2 * time.Minute

// NewGraph opens an empty graph of node key type N and weight type W on the
// paged engine's in-memory mode. codec encodes the node keys and is
// required; weights encodes the edge weights, nil for a weightless graph.
// opts sizes the engine (nil selects every default: a 64 MiB page cache). The
// caller closes the graph (lpg.Graph.Close or CloseCtx), which stops the
// engine and deletes the store.
func NewGraph[N comparable, W any](ctx context.Context, codec txn.Codec[N], weights txn.WeightCodec[W], opts *paged.Options) (*lpg.Graph[N, W], error) {
	pg, err := paged.OpenInMemory(ctx, paged.Config[N, W]{Codec: codec, WeightCodec: weights, Weightless: weights == nil}, opts)
	if err != nil {
		return nil, fmt.Errorf("fixture: open paged graph: %w", err)
	}
	g, err := lpg.NewWithBackend[N, W](pg)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("fixture: wrap paged graph: %w", err), pg.Close(ctx))
	}
	return g, nil
}

// NewStringGraph is NewGraph for the node and weight types every fixture
// uses: string keys (txn.NewStringCodec) and float64 weights
// (txn.NewFloat64WeightCodec), with the default engine options.
func NewStringGraph(ctx context.Context) (*lpg.Graph[string, float64], error) {
	return NewGraph[string, float64](ctx, txn.NewStringCodec(), txn.NewFloat64WeightCodec(), nil)
}

// NewSeedStringGraph is NewStringGraph for a graph a benchmark seeds with
// many small write transactions before it measures reads: the checkpoint age
// is 1 s, so the checkpointer polls every 250 ms (MaxAge/4) and its 256 MiB
// WAL-size trigger takes effect while the seed runs. With the default 5 min
// age the trigger is polled every 75 s, and a seed of ~10^6 implicit writes
// grows an in-memory store's WAL past the 8 GiB RAM drive before the first
// checkpoint (task 3484 FINDING 5349). Reads append no WAL, so the setting
// changes nothing a read benchmark times.
func NewSeedStringGraph(ctx context.Context) (*lpg.Graph[string, float64], error) {
	return NewGraph[string, float64](ctx, txn.NewStringCodec(), txn.NewFloat64WeightCodec(), &paged.Options{CheckpointInterval: time.Second})
}

// TestGraph is NewGraph for a test or benchmark: it fails tb on an open
// error and closes the graph in tb's cleanup, failing tb when the close does.
func TestGraph[N comparable, W any](tb testing.TB, codec txn.Codec[N], weights txn.WeightCodec[W], opts *paged.Options) *lpg.Graph[N, W] {
	tb.Helper()
	g, err := NewGraph(context.Background(), codec, weights, opts)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := g.CloseCtx(ctx); err != nil {
			tb.Errorf("fixture: close paged graph: %v", err)
		}
	})
	return g
}

// CloseAtCleanup closes g in tb's cleanup, failing tb when the close does:
// for a graph a non-test constructor opened (a benchmark package's seeder).
func CloseAtCleanup[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W]) {
	tb.Helper()
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := g.CloseCtx(ctx); err != nil {
			tb.Errorf("fixture: close paged graph: %v", err)
		}
	})
}

// TestStringGraph is TestGraph with NewStringGraph's types and options.
func TestStringGraph(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	return TestGraph[string, float64](tb, txn.NewStringCodec(), txn.NewFloat64WeightCodec(), nil)
}

// shared holds the graphs SharedStringGraph opened, closed by CloseShared.
var shared struct {
	mu     sync.Mutex
	graphs []*lpg.Graph[string, float64]
}

// SharedStringGraph is NewStringGraph for a graph a test package caches across
// tests (a package-level fixture): it outlives any one test, so it fails tb on
// an open error but registers no cleanup with it; the package's TestMain calls
// CloseShared after m.Run.
func SharedStringGraph(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	g, err := NewStringGraph(context.Background())
	if err != nil {
		tb.Fatal(err)
	}
	shared.mu.Lock()
	shared.graphs = append(shared.graphs, g)
	shared.mu.Unlock()
	return g
}

// CloseShared closes every graph SharedStringGraph opened.
func CloseShared() error {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	errs := make([]error, 0, len(shared.graphs))
	for _, g := range shared.graphs {
		errs = append(errs, g.Close())
	}
	shared.graphs = nil
	return errors.Join(errs...)
}

// OpenRecords builds nodes and edges into a new paged store with the paged
// bulk builder (store/bulk.Build: node ids in record order, string keys,
// float64 weights) in a temporary directory under TMPDIR, and opens it
// without fsync: the in-memory mode with a bulk-loaded content, the fast path
// for a benchmark that seeds a large graph it does not measure. The returned
// Fixture's Close closes the store and deletes the directory; its Spec is
// the zero value and it must not be verified (Fixture.Verify).
func OpenRecords(ctx context.Context, nodes []Node, edges []Edge) (*Fixture, error) {
	tmp, err := os.MkdirTemp("", "fixture-records-")
	if err != nil {
		return nil, err
	}
	f := &Fixture{spec: Spec{Target: Memory}, fp: Fingerprint{PageSize: pagefile.PageSize}, memDir: tmp, verified: true}
	dir := filepath.Join(tmp, "store")
	if err := publish(ctx, dir, nodes, edges); err != nil {
		return nil, errors.Join(fmt.Errorf("fixture: build records: %w", err), f.Close())
	}
	if f.opened, err = store.OpenPagedCtx(ctx, dir, StoreOptions(nil), &paged.Options{NoSync: true}); err != nil {
		return nil, errors.Join(fmt.Errorf("fixture: open records: %w", err), f.Close())
	}
	f.graph = f.opened.Graph()
	return f, nil
}

// Publish writes nodes and edges into a new paged store at dir with the paged
// bulk builder (store/bulk.Build): node ids in record order, string keys
// (txn.NewStringCodec), float64 weights (txn.NewFloat64WeightCodec). dir must
// be absent or empty; on error nothing remains. Open the store with
// StoreOptions.
func Publish(ctx context.Context, dir string, nodes []Node, edges []Edge) error {
	return publish(ctx, dir, nodes, edges)
}

// TestRecords is OpenRecords for a test or benchmark: it fails tb on an error
// and closes the store in tb's cleanup.
func TestRecords(tb testing.TB, nodes []Node, edges []Edge) *lpg.Graph[string, float64] {
	tb.Helper()
	f, err := OpenRecords(context.Background(), nodes, edges)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := f.Close(); err != nil {
			tb.Errorf("fixture: close records: %v", err)
		}
	})
	return f.Graph()
}

// TestSeedStringGraph is TestStringGraph with NewSeedStringGraph's options
// (checkpoint age 1 s, so the WAL-size trigger is effective): for tests that
// seed large graphs through many small transactions and time nothing.
func TestSeedStringGraph(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	return TestGraph[string, float64](tb, txn.NewStringCodec(), txn.NewFloat64WeightCodec(), &paged.Options{CheckpointInterval: time.Second})
}

// PagedOf returns the paged engine behind g, or nil when g's backend is
// another implementation of lpg.Backend.
func PagedOf[N comparable, W any](g *lpg.Graph[N, W]) *paged.Graph[N, W] {
	pg, _ := g.Backend().(*paged.Graph[N, W])
	return pg
}
