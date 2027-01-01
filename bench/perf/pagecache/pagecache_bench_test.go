// Package pagecache_test holds the page-cache and I/O benchmarks of the paged
// engine (sprint 382 task 3484, catalogue need N100): what a read costs
// through the bounded page cache when the store is resident and when it is
// not, at the published concurrency levels (1, 8, 64, 256, 1024 goroutines),
// what a checkpoint writes back, and how much undo one statement's repeated
// writes to one record leave behind.
//
// Every read benchmark reports, besides ns/op, B/op and allocs/op:
//
//   - hit-ratio: the pager's hits over hits plus faults during the timed loop
//     (pagecache.PagerStats; B+tree optimistic descents that find a page in
//     the page table without a fault are not counted, as the stats document);
//   - faults/op: pages read from a data file per operation.
//
// The store is an ldbc fixture (bench/perf/fixture, GenLDBC) built once per
// process with the paged bulk builder under TMPDIR, so a test run's -exec
// places it on the RAM drive (CLAUDE.md): the faults are page-cache misses
// served by the RAM drive, never a real device's latency. Each cache regime
// opens its own private copy: "resident" with an arena larger than the store,
// "bounded" with the smallest arena the engine accepts
// (paged.MinPageCacheBytes, 64 pages), so nearly every distinct page read
// faults and the evictor runs.
//
// Run CPU and allocation measurements with GOGRAPH_FSYNC_LATENCY=off; levels
// above 8 goroutines need the user's approval (project cap; granted for task
// 3484 by sprint decision D31).
package pagecache_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func TestMain(m *testing.M) {
	code := m.Run()
	closeShared()
	if code == 0 {
		if err := goleak.Find(); err != nil {
			fmt.Fprintln(os.Stderr, "goleak:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// Published concurrency levels (CLAUDE.md, Reliability and Concurrency
// Mandates).
var levels = []int{1, 8, 64, 256, 1024}

// persons sizes the fixture: GOGRAPH_PAGECACHE_PERSONS overrides the default.
func persons() int {
	if v, err := strconv.Atoi(os.Getenv("GOGRAPH_PAGECACHE_PERSONS")); err == nil && v > 0 {
		return v
	}
	return 20_000
}

// residentCacheBytes is the "resident" arena: larger than the fixture at the
// default size, so a warm loop never faults.
const residentCacheBytes = 512 << 20

// shared is one opened fixture copy per cache regime, built on first use and
// closed by TestMain.
var shared struct {
	mu   sync.Mutex
	data string
	fx   map[string]*fixture.Fixture
}

func closeShared() {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	for _, f := range shared.fx {
		_ = f.Close() // process exit; the private copy is deleted next
		_ = f.Erase() // see above
	}
	if shared.data != "" {
		_ = os.RemoveAll(shared.data) // the benchmark's own temporary data directory
	}
}

// open returns the fixture copy of regime ("resident" or "bounded").
func open(b *testing.B, regime string) *fixture.Fixture {
	b.Helper()
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if f, ok := shared.fx[regime]; ok {
		return f
	}
	if shared.data == "" {
		dir, err := os.MkdirTemp("", "pagecache-bench-")
		if err != nil {
			b.Fatal(err)
		}
		shared.data = dir
		shared.fx = map[string]*fixture.Fixture{}
	}
	cache := int64(residentCacheBytes)
	if regime == "bounded" {
		cache = paged.MinPageCacheBytes
	}
	f, err := fixture.Open(context.Background(), shared.data,
		fixture.Spec{Generator: fixture.GenLDBC, Nodes: persons(), Degree: 8, Seed: 3484, Target: fixture.Store},
		fixture.OpenOptions{PageCacheBytes: cache})
	if err != nil {
		b.Fatal(err)
	}
	shared.fx[regime] = f
	return f
}

// readOp is one read the benchmark times: it reads node id through the
// worker's cursors and returns a value folded into the worker's sink.
type readOp func(ctx context.Context, w *worker, id uint64) (uint64, error)

// worker is one goroutine's pinned view and its reused kernel cursors.
type worker struct {
	view *paged.ReadView[string, float64]
	snap mvcc.Snapshot
	nc   *kernel.NodeCursor
	pc   *kernel.PropertyCursor
	tc   *kernel.RelTraversalCursor
	rng  *rand.Rand
}

func newWorker(v *paged.ReadView[string, float64], seed uint64) *worker {
	k := v.PagedKernel()
	return &worker{view: v, snap: v.PagedSnapshot(), nc: k.NodeCursor(), pc: k.PropertyCursor(), tc: k.RelTraversalCursor(),
		rng: rand.New(rand.NewPCG(seed, 3484))} //nolint:gosec // G404: seeded benchmark input, not a secret
}

func (w *worker) close() {
	w.nc.Close()
	w.pc.Close()
	w.tc.Close()
	w.view.Close()
}

// nodeIDs returns the ids of the nodes in the view. A bulk load leaves free ids
// between them (rmp #4257), and a read of a free one would measure nothing.
func (w *worker) nodeIDs(ctx context.Context) ([]uint64, error) {
	var ids []uint64
	for w.nc.Scan(ctx, w.snap, 1, 0); w.nc.Next(); {
		ids = append(ids, w.nc.ID())
	}
	return ids, w.nc.Err()
}

// pointRead reads node id and every one of its properties.
func pointRead(ctx context.Context, w *worker, id uint64) (uint64, error) {
	ok, err := w.nc.Single(ctx, w.snap, id)
	if err != nil || !ok {
		return 0, err
	}
	if err := w.nc.Properties(w.pc); err != nil {
		return 0, err
	}
	var sum uint64
	for w.pc.Next() {
		sum += uint64(w.pc.Key())
	}
	return sum, w.pc.Err()
}

// expand reads node id's outgoing relationships of every type and the other
// end of each.
func expand(ctx context.Context, w *worker, id uint64) (uint64, error) {
	w.tc.Init(ctx, w.snap, id, record.Outgoing, nil)
	var sum uint64
	for w.tc.Next() {
		sum += w.tc.Other()
	}
	return sum, w.tc.Err()
}

// BenchmarkPageCache times point reads and one-hop expands through the page
// cache, per cache regime and concurrency level. Each of the g goroutines
// pins one read view and draws nodes uniformly from the fixture's with its own
// seeded generator; b.N operations are split across them.
func BenchmarkPageCache(b *testing.B) {
	for _, op := range []struct {
		name string
		fn   readOp
	}{{"point", pointRead}, {"expand", expand}} {
		for _, regime := range []string{"resident", "bounded"} {
			for _, g := range levels {
				b.Run(fmt.Sprintf("op=%s/cache=%s/g=%d", op.name, regime, g), func(b *testing.B) {
					runReads(b, open(b, regime), op.fn, g, regime == "resident")
				})
			}
		}
	}
}

func runReads(b *testing.B, f *fixture.Fixture, op readOp, goroutines int, warm bool) {
	ctx := context.Background()
	pg := fixture.PagedOf(f.Graph())
	workers := make([]*worker, goroutines)
	for i := range workers {
		v, err := pg.View(ctx)
		if err != nil {
			b.Fatal(err)
		}
		rv, ok := v.(*paged.ReadView[string, float64])
		if !ok {
			b.Fatalf("paged view is %T", v)
		}
		workers[i] = newWorker(rv, uint64(i))
	}
	defer func() {
		for _, w := range workers {
			w.close()
		}
	}()
	ids, err := workers[0].nodeIDs(ctx)
	if err != nil || len(ids) == 0 {
		b.Fatalf("fixture %s: %d nodes, %v", f.Spec().Key(), len(ids), err)
	}
	// Warm the resident regime outside the timer so its loop measures hits.
	if warm {
		for _, id := range ids {
			if _, err := op(ctx, workers[0], id); err != nil {
				b.Fatal(err)
			}
		}
	}
	pager := pg.Components().Pager
	before := pager.Stats()
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	sinks := make([]uint64, goroutines)
	for i, w := range workers {
		n := b.N / goroutines
		if i < b.N%goroutines {
			n++
		}
		wg.Add(1)
		go func(i int, w *worker, n int) {
			defer wg.Done()
			for range n {
				v, err := op(ctx, w, ids[w.rng.IntN(len(ids))])
				if err != nil {
					errs[i] = err
					return
				}
				sinks[i] += v
			}
		}(i, w, n)
	}
	wg.Wait()
	b.StopTimer()
	for _, err := range errs {
		if err != nil {
			b.Fatal(err)
		}
	}
	after := pager.Stats()
	reportPager(b, &before, &after)
}

// reportPager reports the hit ratio and the faults per operation between two
// pager readings.
func reportPager(b *testing.B, before, after *pagecache.PagerStats) {
	hits, faults := after.Hits-before.Hits, after.Faults-before.Faults
	ratio := 1.0
	if hits+faults > 0 {
		ratio = float64(hits) / float64(hits+faults)
	}
	b.ReportMetric(ratio, "hit-ratio")
	b.ReportMetric(float64(faults)/float64(b.N), "faults/op")
}

// BenchmarkCheckpointWriteBack times one fuzzy checkpoint of a durable store
// after a fixed batch of committed writes (I/O path: dirty pages written back
// through the pager, the CHECKPOINT record forced). Per checkpoint it reports
// pages-written/op and bytes-written/op from the checkpointer's own counters.
// The writes that dirty the pages are made outside the timer.
func BenchmarkCheckpointWriteBack(b *testing.B) {
	ctx := context.Background()
	f := open(b, "resident")
	eng := cypher.NewEngine(f.Graph())
	cp := fixture.PagedOf(f.Graph()).Components().Checkpoint
	const writesPerCheckpoint = 256
	b.ReportAllocs()
	var pages, bytes uint64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j := range writesPerCheckpoint {
			if err := run(ctx, eng, "MATCH (p:Person {name: $n}) SET p.touched = $v",
				map[string]expr.Value{"n": expr.StringValue("person-" + strconv.Itoa((i*writesPerCheckpoint+j)%persons())), "v": expr.IntegerValue(int64(i))}); err != nil {
				b.Fatal(err)
			}
		}
		before := cp.Stats()
		b.StartTimer()
		if err := cp.RunOnce(ctx); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		after := cp.Stats()
		pages += after.PagesFlushed - before.PagesFlushed
		bytes += after.BytesFlushed - before.BytesFlushed
		b.StartTimer()
	}
	b.ReportMetric(float64(pages)/float64(b.N), "pages-written/op")
	b.ReportMetric(float64(bytes)/float64(b.N), "bytes-written/op")
}

// BenchmarkUndoSameRecord measures the undo one statement leaves when it
// writes the same record repeatedly (coordinator note on task 3484, 3503 NOTE
// 5098): UNWIND range(1, $n) AS i MATCH (n:Hot {k: 1}) SET n.x = i. Each
// execution is one autocommit statement of n SETs to one node. It reports the
// undo bytes and undo records appended per statement and per SET
// (undo.Store.Stats, cumulative since open), and the live undo after the
// statement (undo.Store.LiveUndoBytes) — what a writer-side in-place
// overwrite of a record the transaction already versioned would save.
func BenchmarkUndoSameRecord(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{100, 10_000} {
		b.Run("sets="+strconv.Itoa(n), func(b *testing.B) {
			g := fixture.TestStringGraph(b)
			eng := cypher.NewEngine(g)
			if err := run(ctx, eng, "CREATE (:Hot {k: 1, x: 0})", nil); err != nil {
				b.Fatal(err)
			}
			undo := fixture.PagedOf(g).Components().Undo
			params := map[string]expr.Value{"n": expr.IntegerValue(int64(n))}
			before := undo.Stats()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := run(ctx, eng, "UNWIND range(1, $n) AS i MATCH (n:Hot {k: 1}) SET n.x = i", params); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			after := undo.Stats()
			stmts := float64(b.N)
			b.ReportMetric(float64(after.Bytes-before.Bytes)/stmts, "undo-B/stmt")
			b.ReportMetric(float64(after.Records-before.Records)/stmts, "undo-records/stmt")
			b.ReportMetric(float64(after.Bytes-before.Bytes)/(stmts*float64(n)), "undo-B/set")
			b.ReportMetric(float64(undo.LiveUndoBytes()), "live-undo-B")
		})
	}
}

// run executes one autocommit statement and drains it.
func run(ctx context.Context, eng *cypher.Engine, q string, params map[string]expr.Value) error {
	res, err := eng.RunInTx(ctx, q, params)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close() // the statement's error is the one returned
		return err
	}
	return res.Close()
}
