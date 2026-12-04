package cypher_test

// parallel_governor_bench_test.go — concurrency sweep for the ParallelGovernor
// (rmp #2125).
//
// Every morsel-parallel leaf asks the engine-shared ParallelGovernor for a worker
// budget, and the governor divides GOMAXPROCS by the parallel leaves in flight.
// Under-counting the leaves in flight over-subscribes the cores; the regime where
// that shows is the transition band, where the number of concurrent queries
// approaches the core count. This sweep fires `conc` copies of one query
// concurrently on ONE shared Engine, so they contend for the SAME governor exactly
// as concurrent client queries would, for each of the three parallel leaves:
//
//   - leaf=project:   ParallelScanProject   (MATCH (n) RETURN n.v + 0 AS v)
//   - leaf=count:     ParallelCountScan     (MATCH (n) RETURN count(*) AS c)
//   - leaf=aggregate: ParallelAggregateScan (MATCH (n) RETURN min(n.v) AS m)
//
// One op is one batch of `conc` queries, so the parallel and serial arms do
// identical work at each conc level and their ratio is the pure path effect. The
// serial arm (DisableParallelScan) of leaf=count is the O(1) live-count pushdown,
// which reads a maintained counter instead of scanning.
//
// govSweepN keeps a conc=256 batch of the projection, whose rows are all
// materialised, within a few hundred megabytes.
//
//	GOGRAPH_FSYNC_LATENCY=off go test -run='^$' -bench='BenchmarkParallelGovernor_ConcSweep' -benchmem -count=5 ./cypher/ > sweep.txt
//	benchstat -col /impl sweep.txt
//
// Layer: short.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

const govSweepN = 60_000

func BenchmarkParallelGovernor_ConcSweep(b *testing.B) {
	silenceBenchLogs(b)
	g := seedGraphWithProp(b, govSweepN)
	parEng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{ParallelScanThreshold: 1})
	serEng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{DisableParallelScan: true})

	leaves := []struct{ name, q string }{
		{"project", "MATCH (n) RETURN n.v + 0 AS v"},
		{"count", "MATCH (n) RETURN count(*) AS c"},
		{"aggregate", "MATCH (n) RETURN min(n.v) AS m"},
	}
	for _, leaf := range leaves {
		for _, conc := range []int{1, 8, 64, 256} {
			b.Run(fmt.Sprintf("leaf=%s/conc=%d/impl=parallel", leaf.name, conc), func(b *testing.B) {
				benchConcurrentAgg(b, parEng, conc, leaf.q)
			})
			b.Run(fmt.Sprintf("leaf=%s/conc=%d/impl=serial", leaf.name, conc), func(b *testing.B) {
				benchConcurrentAgg(b, serEng, conc, leaf.q)
			})
		}
	}
}
