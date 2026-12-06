package cypher

// Plan-cache eviction benchmarks (rmp #3047). They drive the production
// [planCache] only, so the same file measures any eviction policy it is given;
// the S3-FIFO adoption was decided by running it on the LRU build (b4c0d682)
// and on the S3-FIFO build. Record:
// docs/benchmarks/cypher-plan-cache-policy-2026-12-02-3047/.

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
)

// evictionBenchKeys returns n distinct query-text keys of realistic length.
func evictionBenchKeys(prefix string, n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("MATCH (n:Person)-[:KNOWS]->(m) WHERE n.id = $id RETURN m.name /* %s%d */", prefix, i)
	}
	return keys
}

// evictionBenchTrace returns length key references: a Zipf(s) stream over
// universe keys, with a fraction oneShot of references replaced by keys seen
// exactly once (ad-hoc, literal-baked query texts).
func evictionBenchTrace(seed uint64, s float64, universe, length int, oneShot float64) []string {
	r := rand.New(rand.NewPCG(seed, 3047)) //nolint:gosec // G404: a reproducible benchmark trace, not a security value
	z := rand.NewZipf(r, s, 1, uint64(universe-1))
	keys := evictionBenchKeys("q", universe)
	once := evictionBenchKeys("once", length)
	trace := make([]string, length)
	for i := range trace {
		if r.Float64() < oneShot {
			trace[i] = once[i]
		} else {
			trace[i] = keys[z.Uint64()]
		}
	}
	return trace
}

// BenchmarkPlanCacheHitRate replays one skewed trace against a fresh cache of
// the default capacity per iteration and reports the hit rate as hit%. A miss
// installs the entry, as Engine does after compiling.
func BenchmarkPlanCacheHitRate(b *testing.B) {
	workloads := []struct {
		name  string
		trace []string
	}{
		{"zipf1.1", evictionBenchTrace(1, 1.1, 50_000, 200_000, 0)},
		{"zipf1.1+oneshot25", evictionBenchTrace(2, 1.1, 50_000, 200_000, 0.25)},
	}
	entry := &planCacheEntry{}
	for _, w := range workloads {
		b.Run("workload="+w.name, func(b *testing.B) {
			var hits, refs int
			for b.Loop() {
				c := newPlanCache(DefaultPlanCacheCapacity)
				for _, k := range w.trace {
					if _, ok := c.get(k); ok {
						hits++
						continue
					}
					c.loadOrStore(k, entry)
				}
				refs += len(w.trace)
			}
			b.ReportMetric(100*float64(hits)/float64(refs), "hit%")
		})
	}
}

// BenchmarkPlanCacheMiss times one miss on a saturated cache: a get that misses
// and the loadOrStore that installs the entry and evicts. allocs/op is the
// allocation cost of a miss. The key pool is 256 times the capacity, so every
// reference is to a key the cache does not hold.
func BenchmarkPlanCacheMiss(b *testing.B) {
	const pool = 256 * DefaultPlanCacheCapacity
	keys := evictionBenchKeys("miss", pool)
	entry := &planCacheEntry{}
	c := newPlanCache(DefaultPlanCacheCapacity)
	for _, k := range keys[:4*DefaultPlanCacheCapacity] {
		c.loadOrStore(k, entry)
	}
	b.ReportAllocs()
	i := 4 * DefaultPlanCacheCapacity
	for b.Loop() {
		k := keys[i%pool]
		i++
		if _, ok := c.get(k); !ok {
			c.loadOrStore(k, entry)
		}
	}
}

// BenchmarkPlanCacheContention runs a warm skewed lookup loop (get, and
// loadOrStore on a miss) at exactly 1, 8 and 64 goroutines; ns/op is wall time
// over all operations of all goroutines.
func BenchmarkPlanCacheContention(b *testing.B) {
	const traceLen = 1 << 16
	entry := &planCacheEntry{}
	for _, g := range []int{1, 8, 64} {
		b.Run(fmt.Sprintf("g=%d", g), func(b *testing.B) {
			c := newPlanCache(DefaultPlanCacheCapacity)
			traces := make([][]string, g)
			for i := range traces {
				traces[i] = evictionBenchTrace(uint64(100+i), 1.1, 4096, traceLen, 0)
			}
			for _, k := range traces[0] {
				if _, ok := c.get(k); !ok {
					c.loadOrStore(k, entry)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			var wg sync.WaitGroup
			for i := range g {
				ops := b.N / g
				if i < b.N%g {
					ops++
				}
				tr := traces[i]
				wg.Go(func() {
					for j := range ops {
						k := tr[j&(traceLen-1)]
						if _, ok := c.get(k); !ok {
							c.loadOrStore(k, entry)
						}
					}
				})
			}
			wg.Wait()
		})
	}
}
