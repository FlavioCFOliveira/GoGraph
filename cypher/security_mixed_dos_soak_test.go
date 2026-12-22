//go:build soak || nightly

package cypher_test

// security_mixed_dos_soak_test.go — SOAK-layer mixed denial-of-service workload.
//
// Activated by: go test -tags=soak ./cypher/...  (or -tags=nightly, or SOAK_FULL=1)
// Not part of the short-layer (PR-CI) run.
//
// This test runs a sustained, concurrent mix of the expression- and
// pattern-level cost amplifiers exercised by the short-layer security tests —
// doubling reduce (#1475), nested comprehensions (#1475), reduce loops under a
// deadline (#1477), and per-row-budgeted variable-length expansion (#1478) —
// against a single shared engine for a bounded duration, under a process-wide
// soft memory limit (GOMEMLIMIT). It asserts the module degrades gracefully
// rather than catastrophically:
//
//   - no goroutine OOMs or panics the process (the engine's recover boundary and
//     the bounded magnitudes keep every individual query in check);
//   - what the queries hold does not grow without bound across the run (each
//     query's intermediate lists are released), see [secCypherHeldBytes];
//   - the operator/row paths that honour context remain cancellable under load.
//
// All magnitudes are deliberately SMALL (2^16–2^18 element lists, ≤256-row VLE
// fan-out) so the aggregate live set stays in the low tens of MB and the soft
// GOMEMLIMIT (256 MiB) is never actually breached — the limit is a guard rail,
// not a target. The test never allocates multi-GB and never runs unbounded.

import (
	"context"
	"errors"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// secCypherSoakMemLimit is the process-wide soft memory limit imposed for the
// duration of the soak. It is a guard rail far above the workload's true live
// set (low tens of MB): if a regression made any query's intermediate list
// unbounded, the GC would thrash and the run would slow to a crawl rather than
// the host being OOM-killed, surfacing the regression as a timeout instead of a
// crash.
const secCypherSoakMemLimit = 256 << 20 // 256 MiB

// secCypherSoakDuration bounds the run. Kept short enough to fit comfortably in
// the soak job's budget while exercising thousands of iterations across workers.
const secCypherSoakDuration = 20 * time.Second

// secCypherSoakWorkers is the concurrency level. Each worker hammers the shared
// engine with a rotating mix of the cost-amplifier queries.
const secCypherSoakWorkers = 8

// TestSec_Cypher_MixedDoSWorkload runs the bounded mixed-workload soak.
func TestSec_Cypher_MixedDoSWorkload(t *testing.T) {
	eng, baseline := secCypherSoakEngine(t)
	iterations, peak := secCypherSoak(t, eng, secCypherSoakQueries(), secCypherSoakWorkers, secCypherSoakDuration)
	if iterations == 0 {
		t.Fatal("workload completed zero iterations — the soak did not run")
	}
	if peak >= secCypherSoakMemLimit {
		t.Fatalf("the queries hold %d bytes, at least the soft memory limit %d — a query's intermediate allocation is not bounded/released", peak, secCypherSoakMemLimit)
	}
	t.Logf("mixed DoS soak: %d iterations across %d workers in %v; held before %d, at the peak %d (soft limit %d)",
		iterations, secCypherSoakWorkers, secCypherSoakDuration, baseline, peak, secCypherSoakMemLimit)

	// Cancellability under load: a fresh large scan against an already-cancelled
	// context must not run unbounded even while the engine has been hammered.
	secCypherSoakAssertCancellable(t, eng)
}

// TestSec_Cypher_MixedDoSWorkload_FindsUnboundedQuery proves that the measure of the
// soak can fail: it finds a query that collects 2 lists of 8 million values, which no
// default limit of the engine stops. The query runs alone, so that the test itself
// holds no more than that query does.
func TestSec_Cypher_MixedDoSWorkload_FindsUnboundedQuery(t *testing.T) {
	eng, _ := secCypherSoakEngine(t)
	const unbounded = "UNWIND range(1, 8000000) AS x WITH collect(x) AS a, collect(-x) AS b RETURN reduce(s = 0, i IN a | s + i) + size(b) AS s"
	if _, peak := secCypherSoak(t, eng, []string{unbounded}, 1, 10*time.Second); peak < secCypherSoakMemLimit {
		t.Errorf("the queries hold %d bytes at the peak, want at least %d with a query that has no bound", peak, secCypherSoakMemLimit)
	} else {
		t.Logf("held at the peak %d", peak)
	}
}

// secCypherHeldBytes returns the bytes of the heap that are in use, garbage left out.
//
// The size of the heap itself says how far the collector is behind: under a loaded
// host it reached 531 MB, and at a peak of 303 MB a collection left 112 MB (rmp #3892).
// A collection also keeps what is allocated while it runs, which the next one frees, so
// the least of three in a row is taken. What a query holds outlives them all.
func secCypherHeldBytes() uint64 {
	held := ^uint64(0)
	for range 3 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		held = min(held, ms.HeapAlloc)
	}
	return held
}

// secCypherSoakEngine returns an engine over a small graph, warmed up, under the soft
// memory limit, and the bytes held before the soak.
func secCypherSoakEngine(t *testing.T) (*cypher.Engine, uint64) {
	t.Helper()
	t.Cleanup(func() { goleak.VerifyNone(t) }) // first cleanup: runs after the graph closes

	// Impose the soft memory limit for the test, restoring the prior value on
	// exit so other tests in the same binary are unaffected.
	prevLimit := debug.SetMemoryLimit(-1) // read current
	debug.SetMemoryLimit(secCypherSoakMemLimit)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

	// A single shared engine over a small VLE chain, exercised concurrently.
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	secCypherBuildChain(t, eng, 8) // 8-edge chain for the VLE workload

	// Measured after the warm-up, so that growth is what is seen, not start-up.
	secCypherWarmup(t, eng)
	return eng, secCypherHeldBytes()
}

// secCypherSoak runs queries on eng from workers goroutines for d. It
// returns how many ran and the most bytes held at a sample ([secCypherHeldBytes]).
func secCypherSoak(t *testing.T, eng *cypher.Engine, queries []string, workers int, d time.Duration) (ran, peak uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()

	var (
		iterations atomic.Uint64
		panics     atomic.Uint64
		wg         sync.WaitGroup
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					// The engine converts in-query panics to errors; a panic that
					// reaches here would be a test-harness bug, but count it so the
					// assertion below fails loudly rather than the goroutine dying
					// silently.
					panics.Add(1)
				}
			}()
			i := seed
			for ctx.Err() == nil {
				q := queries[i%len(queries)]
				secCypherSoakRunOne(ctx, eng, q)
				iterations.Add(1)
				i++
			}
		}(w)
	}

	// While the workers run, sample what they hold. A climb toward the limit is a
	// per-query list that is not bounded or not released.
	sampleStop := make(chan struct{})
	var sampleWG sync.WaitGroup
	sampleWG.Add(1)
	go func() {
		defer sampleWG.Done()
		tk := time.NewTicker(500 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-sampleStop:
				return
			case <-tk.C:
				peak = max(peak, secCypherHeldBytes())
			}
		}
	}()

	wg.Wait()
	close(sampleStop)
	sampleWG.Wait()

	if got := panics.Load(); got != 0 {
		t.Fatalf("workload raised %d panic(s) that escaped the engine boundary", got)
	}
	return iterations.Load(), peak
}

// secCypherSoakQueries returns the fixed, small-magnitude query mix.
func secCypherSoakQueries() []string {
	const dblExp = 16 // 2^16 = 65536-element doubling reduce
	const cubeN = 16  // 16^3 = 4096 nested-comprehension elements
	const sumN = 200_000
	return []string{
		// #1475 doubling reduce (bounded list growth).
		"RETURN size(reduce(acc=[0], i IN range(1," + strconv.Itoa(dblExp) + ") | acc + acc)) AS s",
		// #1475 nested comprehension (bounded N^3).
		"RETURN size([a IN range(1," + strconv.Itoa(cubeN) + ") | [b IN range(1," + strconv.Itoa(cubeN) + ") | [c IN range(1," + strconv.Itoa(cubeN) + ") | a+b+c]]]) AS s",
		// #1477 reduce sum (loop work; runs to completion, used here for churn).
		"RETURN reduce(acc=0, i IN range(1," + strconv.Itoa(sumN) + ") | acc + i) AS r",
		// #1478 per-row-budgeted VLE driven by a small fan-out (≤ 64 rows).
		"UNWIND range(1,64) AS s MATCH (a:Hub {id:0})-[:R*1..8]->(x) RETURN s, x",
		// A plain bounded scan to keep a cancellable path in the mix.
		"UNWIND range(0, 9999) AS x RETURN x",
	}
}

// secCypherSoakRunOne runs q under ctx and fully drains/closes the result,
// ignoring errors (a context error under load is expected and benign). It never
// fails the test directly; failures are surfaced by the aggregate assertions.
func secCypherSoakRunOne(ctx context.Context, eng *cypher.Engine, q string) {
	res, err := eng.Run(ctx, q, nil)
	if err != nil {
		return
	}
	for res.Next() {
		_ = res.Record()
	}
	_ = res.Err()
	_ = res.Close()
}

// secCypherWarmup runs each query-mix entry once so first-touch allocation
// (plan-cache population, lexer/parser warm paths) is excluded from the heap
// baseline.
func secCypherWarmup(t *testing.T, eng *cypher.Engine) {
	t.Helper()
	for _, q := range secCypherSoakQueries() {
		secCypherSoakRunOne(context.Background(), eng, q)
	}
}

// secCypherSoakAssertCancellable repeats the positive #1477 lock-in after the
// soak: the row/operator path must still honour cancellation under a warmed,
// hammered engine.
func secCypherSoakAssertCancellable(t *testing.T, eng *cypher.Engine) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := eng.Run(ctx, `UNWIND range(0, 9999999) AS x RETURN x`, nil)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("post-soak scan rejected with a non-context error: %v", err)
		}
		return
	}
	defer func() { _ = res.Close() }()
	rows := 0
	for res.Next() {
		rows++
		if rows > 1_000_000 {
			t.Fatalf("post-soak scan emitted >1M rows under a cancelled context — operator-level cancellation regressed under load")
		}
	}
}
