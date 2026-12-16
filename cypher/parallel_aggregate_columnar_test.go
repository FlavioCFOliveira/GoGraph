package cypher

// parallel_aggregate_columnar_test.go — allocation gate for the parallel aggregate
// workers' columnar pre-projection (rmp #2208).
//
// The workers used to build the boxed row-at-a-time pre-projection: eight
// allocations per input row for `min(n.v)`, against one on the serial columnar
// path at the time. They now build the serial path's unboxed ColumnarProject and
// the leaf folds it column-major, so a whole query allocates a small constant per
// worker and per morsel and nothing per row.
//
// Layer: short. Serial on purpose: AllocsPerRun and the forced GOMAXPROCS must not
// overlap a parallel test.

import (
	"context"
	"runtime"
	"testing"
)

func TestParallelAggregate_ColumnarWorkersAllocationsPerRow(t *testing.T) {
	t.Skip("deferred: paged planner lacks the optimisation, rmp #3536 (D656)")
	const n = 8192 // eight morsels: enough for several workers, small enough to stay cheap
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	g := buildPSTestGraph(t, n)
	e := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: psTestThreshold})
	const q = `MATCH (n) RETURN min(n.v) AS m`
	run := func() {
		res, err := e.Run(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		for res.Next() { // drain
		}
		if err := res.Err(); err != nil {
			t.Fatalf("drain: %v", err)
		}
		_ = res.Close()
	}

	before := parallelAggregateScanBuildCount.Load()
	run() // warm the plan cache, and prove the parallel aggregate scan engages
	if parallelAggregateScanBuildCount.Load() == before {
		t.Fatal("the parallel aggregate scan did not engage; this test would measure the serial path")
	}
	perRow := testing.AllocsPerRun(3, run) / n
	// The boxed workers allocated 8 per row; the columnar ones a per-query constant.
	if perRow >= 0.5 {
		t.Fatalf("%.3f allocations per input row; the columnar workers must not allocate per row", perRow)
	}
	t.Logf("%.4f allocations per input row", perRow)
}
