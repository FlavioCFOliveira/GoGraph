package cypher

// memtrack_3378_internal_test.go — rmp #3378 S1–S3: the statement memory pool
// as the engine uses it. Calibration of the Q073 shape against the live heap,
// oversubscription under a 64 MiB budget, cancellation while waiting for
// admission and while executing, and the point lookup that never touches the
// pool.
//
// Layer: short. The calibration and the oversubscription test are not parallel:
// one reads the live heap, the other samples the pool.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// mem3378Engine returns an in-memory engine with opts, seeded by setup.
func mem3378Engine(t testing.TB, opts *EngineOptions, setup ...string) *Engine {
	t.Helper()
	eng := NewEngineWithOptions(lpg.New[string, float64](adjlist.Config{}), *opts)
	t.Cleanup(func() { _ = eng.Close() })
	for _, q := range setup {
		if _, err := mem3378Drain(eng.RunInTx(context.Background(), q, nil)); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
	}
	return eng
}

// mem3378Drain drains res and returns its row count and first error.
func mem3378Drain(res *Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Close() }()
	n := 0
	for res.Next() {
		n++
	}
	return n, res.Err()
}

// mem3378SortSetup creates 20 000 nodes carrying a 40-byte string; sorting them
// retains about 4 MB, well past a Local's 32 KiB slack.
var mem3378SortSetup = []string{
	`UNWIND range(1, 20000) AS i CREATE (:R {k: i, s: 'value-' + toString(i) + '-padding-padding-padding'})`,
	`CREATE CONSTRAINT r_k FOR (n:R) REQUIRE n.k IS UNIQUE`,
}

const (
	mem3378Sort   = `MATCH (n:R) RETURN n.s AS s ORDER BY s DESC`
	mem3378Lookup = `MATCH (n:R {k: $k}) RETURN n.k AS k, n.s AS s`
)

func liveHeap3378() int64 {
	runtime.GC()
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

// TestMemtrackCalibrationQ073 measures the statement's tracked bytes against the
// live heap while the Q073 shape holds its whole aggregation: one group per
// name variant, each with a DISTINCT collect of tax numbers (DECISION 3942 S1,
// target band [0.5, 1.5]).
func TestMemtrackCalibrationQ073(t *testing.T) {
	const entities = 100_000
	eng := mem3378Engine(t, &EngineOptions{},
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:Entity {nif: 'PT' + toString(500000000 + i),
		   names: ['Name ' + toString(i %% 40000), ' NAME ' + toString((i * 7) %% 40000), 'name ' + toString((i * 13) %% 40000) + ' ']})`, entities))
	const q = `MATCH (e:Entity)
WHERE e.nif IS NOT NULL
UNWIND e.names AS variant
WITH toLower(trim(variant)) AS name, collect(DISTINCT e.nif) AS nifs
WHERE size(nifs) >= 2
RETURN name, nifs, size(nifs) AS holders
ORDER BY holders DESC, name
LIMIT $limit`
	params := map[string]expr.Value{"limit": expr.IntegerValue(200)}
	entry, autoParams, err := eng.parseAndAnalyse(q)
	if err != nil {
		t.Fatal(err)
	}
	params = mergeAutoParams(params, autoParams)
	if !entry.memRetains {
		t.Fatal("the Q073 shape is not recognised as retaining memory")
	}
	// Warm every cache the statement builds, and reclaim the setup write's
	// version history, so neither moves the live heap while it is measured.
	if _, err := mem3378Drain(eng.Run(context.Background(), q, params)); err != nil {
		t.Fatal(err)
	}
	eng.g.ReclaimNow()

	ctx, st, err := eng.memPool.Begin(context.Background(), 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	snap := eng.g.BeginRead()
	defer eng.g.EndRead(snap)
	op, _, err := eng.buildReadPhysical(ctx, entry, entry.plan, params, newNowAwareRegistry(eng.reg, time.Now()), nil, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := liveHeap3378()
	if err := op.Init(ctx); err != nil {
		t.Fatal(err)
	}
	var row exec.Row
	if ok, err := op.Next(&row); !ok || err != nil {
		t.Fatalf("first row: %v, %v", ok, err)
	}
	live := liveHeap3378() - base
	tracked := st.Used()
	runtime.KeepAlive(op)
	ratio := float64(tracked) / float64(live)
	t.Logf("Q073 shape over %d entities: tracked %d B (grants, chunk-rounded), live %d B, ratio %.3f", entities, tracked, live, ratio)
	if ratio < 0.5 || ratio > 1.5 {
		t.Errorf("Q073 tracked/live = %.3f, outside [0.5, 1.5]", ratio)
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestMemoryOversubscription_3378 runs 64 goroutines of a ~4 MB sort against a
// 64 MiB pool: the pool never exceeds its limit, every refusal is the typed
// transient error, statements that are admitted complete, and every byte and
// every waiter is returned at the end.
func TestMemoryOversubscription_3378(t *testing.T) {
	const budget = 64 << 20
	eng := mem3378Engine(t, &EngineOptions{MemoryBudget: budget, MemoryAdmissionWait: 2 * time.Second}, mem3378SortSetup...)
	pool := eng.memPool

	var peak atomic.Int64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			if u := pool.Used(); u > peak.Load() {
				peak.Store(u)
			}
			select {
			case <-stop:
				return
			default:
				runtime.Gosched()
			}
		}
	}()

	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				n, err := mem3378Drain(eng.Run(context.Background(), mem3378Sort, nil))
				switch {
				case err == nil && n == 20000:
					ok.Add(1)
				case errors.Is(err, ErrMemoryPoolExhausted):
					refused.Add(1)
				default:
					t.Errorf("Run = %d rows, %v; want 20000 rows or ErrMemoryPoolExhausted", n, err)
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-sampled

	t.Logf("64 goroutines x 3 sorts under %d MiB: %d completed, %d refused, pool peak %d B", budget>>20, ok.Load(), refused.Load(), peak.Load())
	if peak.Load() > budget {
		t.Fatalf("pool peaked at %d B over its %d B budget", peak.Load(), budget)
	}
	if ok.Load() == 0 {
		t.Fatal("no statement completed")
	}
	if u, w := pool.Used(), pool.Waiting(); u != 0 || w != 0 {
		t.Fatalf("after the run: pool used %d, waiting %d; want 0, 0", u, w)
	}
}

// TestMemoryAdmission_3378 saturates the pool and checks that a statement with
// a learned peak waits and then fails with the typed error, that its context
// ends the wait, that a point lookup is never admitted at all, and that the
// statement runs once the pool frees up.
func TestMemoryAdmission_3378(t *testing.T) {
	t.Parallel()
	const budget = 64 << 20
	eng := mem3378Engine(t, &EngineOptions{MemoryBudget: budget, MemoryAdmissionWait: 50 * time.Millisecond}, mem3378SortSetup...)

	// Learn the sort's peak.
	if _, err := mem3378Drain(eng.Run(context.Background(), mem3378Sort, nil)); err != nil {
		t.Fatal(err)
	}
	entry, _, err := eng.parseAndAnalyse(mem3378Sort)
	if err != nil {
		t.Fatal(err)
	}
	if entry.memPeak.Load() <= 0 {
		t.Fatalf("learned peak = %d, want > 0", entry.memPeak.Load())
	}

	_, hold, err := eng.memPool.Begin(context.Background(), budget, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if _, err := mem3378Drain(eng.Run(context.Background(), mem3378Sort, nil)); !errors.Is(err, ErrMemoryPoolExhausted) {
		t.Fatalf("Run on a full pool = %v, want ErrMemoryPoolExhausted", err)
	}
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Fatalf("refused after %v, before the 50ms admission wait", d)
	}

	// The context ends a long wait. The engine is not running anything else, so
	// widening its wait here races with nothing.
	eng.memAdmissionWait = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	canceller := make(chan struct{})
	go func() {
		defer close(canceller)
		for eng.memPool.Waiting() == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
	}()
	start = time.Now()
	_, err = mem3378Drain(eng.Run(ctx, mem3378Sort, nil))
	cancel()
	<-canceller
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run cancelled while waiting = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the cancelled wait took %v", d)
	}
	eng.memAdmissionWait = 50 * time.Millisecond

	// A point lookup retains nothing: it is neither admitted nor accounted.
	n, err := mem3378Drain(eng.Run(context.Background(), mem3378Lookup, map[string]expr.Value{"k": expr.IntegerValue(7)}))
	if err != nil || n != 1 {
		t.Fatalf("point lookup on a full pool = %d rows, %v; want 1 row", n, err)
	}
	if u := eng.memPool.Used(); u != budget {
		t.Fatalf("pool used %d after the refusals, want only the holder's %d", u, budget)
	}

	hold.Close()
	if n, err := mem3378Drain(eng.Run(context.Background(), mem3378Sort, nil)); err != nil || n != 20000 {
		t.Fatalf("Run after the pool freed = %d rows, %v", n, err)
	}
	if u, w := eng.memPool.Used(), eng.memPool.Waiting(); u != 0 || w != 0 {
		t.Fatalf("pool used %d, waiting %d; want 0, 0", u, w)
	}
}

// cancelAfterErrCalls reports itself live for its first n Err calls and
// cancelled afterwards, so a test can cancel a statement while it executes
// without racing a goroutine against it.
type cancelAfterErrCalls struct {
	context.Context //nolint:containedctx // a context.Context implementation wraps its parent by definition
	n               int64
	calls           atomic.Int64
}

func (c *cancelAfterErrCalls) Err() error {
	if c.calls.Add(1) > c.n {
		return context.Canceled
	}
	return nil
}

// TestMemoryCancelDuringExecution_3378 cancels an accounted sort while it
// buffers: the statement reports the cancellation and returns every byte.
func TestMemoryCancelDuringExecution_3378(t *testing.T) {
	t.Parallel()
	eng := mem3378Engine(t, &EngineOptions{MemoryBudget: 64 << 20}, mem3378SortSetup...)
	// Learn the peak, so the cancelled run is admitted with a reservation too.
	if _, err := mem3378Drain(eng.Run(context.Background(), mem3378Sort, nil)); err != nil {
		t.Fatal(err)
	}
	ctx := &cancelAfterErrCalls{Context: context.Background(), n: 4}
	_, err := mem3378Drain(eng.Run(ctx, mem3378Sort, nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run cancelled during execution = %v, want context.Canceled", err)
	}
	if u := eng.memPool.Used(); u != 0 {
		t.Fatalf("pool used %d after the cancelled statement, want 0", u)
	}
}

// TestMemoryStatementLimit_3378: a read over MaxStatementMemory fails with the
// client error even when the pool only tracks, and a statement that fits is
// unaffected.
func TestMemoryStatementLimit_3378(t *testing.T) {
	t.Parallel()
	eng := mem3378Engine(t, &EngineOptions{MaxStatementMemory: 1 << 20}, mem3378SortSetup...)
	if _, err := mem3378Drain(eng.Run(context.Background(), mem3378Sort, nil)); !errors.Is(err, ErrStatementMemoryExceeded) {
		t.Fatalf("Run over the statement limit = %v, want ErrStatementMemoryExceeded", err)
	}
	if n, err := mem3378Drain(eng.Run(context.Background(), `MATCH (n:R) WHERE n.k <= 100 RETURN n.s AS s ORDER BY s`, nil)); err != nil || n != 100 {
		t.Fatalf("small sort = %d rows, %v; want 100 rows", n, err)
	}
	if u := eng.memPool.Used(); u != 0 {
		t.Fatalf("pool used %d, want 0", u)
	}

	off := mem3378Engine(t, &EngineOptions{MemoryBudget: -1, MaxStatementMemory: 1 << 20}, mem3378SortSetup...)
	if off.memPool != nil {
		t.Fatal("a negative MemoryBudget left tracking on")
	}
	if n, err := mem3378Drain(off.Run(context.Background(), mem3378Sort, nil)); err != nil || n != 20000 {
		t.Fatalf("Run with tracking off = %d rows, %v; want 20000 rows", n, err)
	}
}
