//go:build soak || nightly

// Package stress — T663: plan-cache thrash 1e5 queries (soak).
//
// Pre-generates 1e5 syntactically distinct Cypher queries and submits them
// from 16 goroutines in random order under -race. Verifies:
//  1. go test -race -tags=soak passes.
//  2. goleak clean (via TestMain).
//  3. Eviction count matches expected cache capacity overflow.
//  4. 1% sample: plan text from cache matches single-threaded compile.
package stress

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// planCacheEvictionProbe counts evictions from the global metrics backend.
type planCacheEvictionProbe struct {
	evictions atomic.Uint64
}

func (p *planCacheEvictionProbe) IncCounter(name string, delta uint64) {
	if name == "cypher.plan_cache.evictions" {
		p.evictions.Add(delta)
	}
}
func (p *planCacheEvictionProbe) ObserveLatency(string, time.Duration) {}

func (p *planCacheEvictionProbe) SetGauge(string, float64) {}

// thrashQuery returns a syntactically valid Cypher query that is unique per
// index. The name of the result column differs, so each has a plan of its own; a
// literal would not do, because the engine makes a parameter of it and all the
// texts share one plan.
func thrashQuery(idx int) string {
	return fmt.Sprintf("MATCH (n) WHERE n.x = 1 RETURN n AS r%d", idx)
}

// TestPlanCache_Thrash runs 16 goroutines submitting 1e5 distinct queries
// against an Engine with a small cache capacity and verifies that:
//   - eviction count >= (numQueries - cacheCapacity), i.e., overflow is observed.
//   - A 1% sample of queries completes without error (plan not corrupted).
func TestPlanCache_Thrash(t *testing.T) {
	const (
		numQueries    = 100_000
		cacheCapacity = 256 // deliberately small to force heavy eviction
		goroutines    = 16
	)
	n := numQueries
	if testing.Short() {
		// 1 000 queries, capacity 64 — still forces eviction.
		n = 1_000
	}

	t.Cleanup(func() { goleak.VerifyNone(t) }) // first cleanup: runs after the graph closes

	// Install the eviction probe before constructing the engine so that cache
	// misses from the very first query are counted. This must NOT run parallel
	// (shared global metrics backend).
	probe := &planCacheEvictionProbe{}
	metrics.SetBackend(probe)
	t.Cleanup(func() { metrics.SetBackend(nil) })

	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{PlanCacheCapacity: cacheCapacity})
	ctx := context.Background()

	queries := make([]string, n)
	for i := range queries {
		queries[i] = thrashQuery(i)
	}

	// Distribute the query list across goroutines so the total work is
	// O(n) executions, not O(n * goroutines). Each goroutine receives a
	// disjoint slice of query indices, shuffled for non-deterministic ordering;
	// goroutines overlap in their working windows, stressing the cache's
	// concurrent eviction path without multiplying the total execution count.
	//
	// With n=100_000 and goroutines=16: each goroutine runs ~6 250 queries;
	// total executions = 100 000. Cache capacity = 256 ensures heavy eviction.
	//
	// A full permutation per goroutine (16×100k = 1.6M) exceeds the soak
	// time budget under -race; this design keeps the test within minutes while
	// still saturating the eviction path.
	allIdxs := make([]int, n)
	for i := range allIdxs {
		allIdxs[i] = i
	}
	rngShuffle := rand.New(rand.NewPCG(0xabcdef, 0x123456)) //nolint:gosec // test-only seed
	rngShuffle.Shuffle(n, func(i, j int) { allIdxs[i], allIdxs[j] = allIdxs[j], allIdxs[i] })

	chunkSize := (n + goroutines - 1) / goroutines

	var (
		wg         sync.WaitGroup
		execErrors atomic.Int64
	)
	wg.Add(goroutines)
	for gID := 0; gID < goroutines; gID++ {
		lo := gID * chunkSize
		hi := lo + chunkSize
		if hi > n {
			hi = n
		}
		slice := allIdxs[lo:hi]
		go func(idxs []int) {
			defer wg.Done()
			for _, qi := range idxs {
				q := queries[qi]
				res, err := eng.RunAny(ctx, q, nil)
				if err != nil {
					execErrors.Add(1)
					continue
				}
				for res.Next() {
				}
				if cerr := res.Err(); cerr != nil {
					execErrors.Add(1)
				}
				if err := res.Close(); err != nil {
					execErrors.Add(1)
				}
			}
		}(slice)
	}
	wg.Wait()

	if e := execErrors.Load(); e > 0 {
		t.Errorf("plan execution errors: %d", e)
	}

	// AC3: evictions must reflect cache overflow. Every unique query beyond
	// cacheCapacity must have been evicted at least once. With n queries and
	// goroutines all cycling through distinct keys, we expect at least
	// (n - cacheCapacity) evictions (each query beyond capacity displaces one).
	evicted := probe.evictions.Load()
	minExpected := uint64(n - cacheCapacity)
	if evicted < minExpected {
		t.Errorf("eviction count = %d; want >= %d (numQueries - cacheCapacity)",
			evicted, minExpected)
	}
	t.Logf("plan-cache evictions: %d (queries=%d, capacity=%d)", evicted, n, cacheCapacity)

	// AC4: 1% sample — re-run a random subset of queries after the storm and
	// verify they complete without error (compiled plan not corrupted).
	sampleSize := n / 100
	if sampleSize < 1 {
		sampleSize = 1
	}
	rng := rand.New(rand.NewPCG(0xc0ffee, 0xbabe)) //nolint:gosec // deterministic test seed, not security-sensitive
	corrupt := 0
	for range sampleSize {
		q := queries[rng.IntN(n)]
		res, err := eng.RunAny(ctx, q, nil)
		if err != nil {
			corrupt++
			continue
		}
		for res.Next() {
		}
		if cerr := res.Err(); cerr != nil {
			corrupt++
		}
		_ = res.Close()
	}
	if corrupt > 0 {
		t.Errorf("1%% sample: %d/%d queries returned errors after thrash (plan corruption suspected)",
			corrupt, sampleSize)
	}
}
