package cypher

// all_nodes_count_scan_diff_test.go — differential + correctness tests for the
// serial full-node count pushdown (#2113 / #2066): a group-by-less count(*) /
// count(<scan-var>) over a bare full-node scan reads the maintained live-node
// count in O(1) instead of scanning every node. Bit-identical because WalkNodeIDs
// skips tombstones, so a bare scan emits exactly LiveOrder() rows.
//
// The tests assert the pushdown ENGAGES below the parallel threshold, when the
// parallel path is disabled, and — since rmp #3192 — ABOVE the threshold with the
// parallel path enabled, where the parallel count reduce used to claim the shape
// first and walk every node; and that the count is bit-identical to a full serial
// scan even after deletions leave tombstones.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// countViaScan computes the live-node count by materialising every node row (the
// pre-#2113 full O(N) scan), so the O(1) pushdown can be proven bit-identical to it.
func countViaScan(t *testing.T, e *Engine) int64 {
	t.Helper()
	res, err := e.Run(context.Background(), `MATCH (n) RETURN n`, nil)
	if err != nil {
		t.Fatalf("scan-count Run: %v", err)
	}
	var n int64
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("scan-count Err: %v", err)
	}
	_ = res.Close()
	return n
}

// TestAllNodesCountPushdown_BelowThreshold proves the O(1) pushdown engages on a
// small graph (below the parallel threshold) for count(*) and count(n), and that
// the result equals the full-scan count.
func TestAllNodesCountPushdown_BelowThreshold(t *testing.T) {
	g := buildPSTestGraph(t, 40) // 40 < psTestThreshold (50): parallel declines
	e := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: psTestThreshold})
	want := countViaScan(t, e)

	for _, q := range []string{
		`MATCH (n) RETURN count(*) AS c`,
		`MATCH (n) RETURN count(n) AS c`,
	} {
		before := allNodesCountScanBuildCount.Load()
		got := drainSortedPS(t, e, q)
		if allNodesCountScanBuildCount.Load() == before {
			t.Errorf("O(1) count pushdown did not engage for %q below threshold", q)
		}
		if len(got) != 1 || got[0] != fmt.Sprintf("c=%d", want) {
			t.Errorf("count %q = %v, want [c=%d]", q, got, want)
		}
	}
}

// TestAllNodesCountPushdown_ParallelDisabled proves the O(1) pushdown engages even
// above the threshold when the parallel path is disabled (it is the serial count
// pushdown), and never engages the parallel reduce.
func TestAllNodesCountPushdown_ParallelDisabled(t *testing.T) {
	g := buildPSTestGraph(t, 200) // above threshold
	e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})

	before := allNodesCountScanBuildCount.Load()
	pbefore := parallelCountScanBuildCount.Load()
	got := drainSortedPS(t, e, `MATCH (n) RETURN count(*) AS c`)
	if allNodesCountScanBuildCount.Load() == before {
		t.Error("O(1) count pushdown did not engage with the parallel path disabled")
	}
	if parallelCountScanBuildCount.Load() != pbefore {
		t.Error("parallel count reduce engaged on a parallel-disabled engine")
	}
	if len(got) != 1 || got[0] != "c=200" {
		t.Errorf("count = %v, want [c=200]", got)
	}
}

// TestAllNodesCountPushdown_AboveThresholdUsesTheCountStore is rmp #3192's plan
// gate: above the parallel threshold, with the parallel path enabled, a bare
// count is planned as the O(1) AllNodesCountScan and NOT as the ParallelCountScan
// that walks every node. Both recognisers admit the shape, so only their order
// decides; at 5febaa9b the reduce was tried first and this test fails there.
//
// The plan is read through EXPLAIN, which shows the tree that runs, and the
// build counters confirm it independently of the rendering.
func TestAllNodesCountPushdown_AboveThresholdUsesTheCountStore(t *testing.T) {
	const n = 4 * psTestThreshold
	g := buildPSTestGraph(t, n)
	e := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: psTestThreshold})

	for _, q := range []string{
		`MATCH (n) RETURN count(*) AS c`,
		`MATCH (n) RETURN count(n) AS c`,
	} {
		plan, err := e.Explain(q, nil)
		if err != nil {
			t.Fatalf("Explain(%q): %v", q, err)
		}
		if !strings.Contains(plan, "AllNodesCountScan") || strings.Contains(plan, "ParallelCountScan") {
			t.Errorf("%q above the parallel threshold planned:\n%s\nwant AllNodesCountScan, the "+
				"O(1) count store, and no ParallelCountScan (rmp #3192)", q, plan)
		}
		abefore := allNodesCountScanBuildCount.Load()
		pbefore := parallelCountScanBuildCount.Load()
		got := drainSortedPS(t, e, q)
		if allNodesCountScanBuildCount.Load() == abefore || parallelCountScanBuildCount.Load() != pbefore {
			t.Errorf("%q: the run built the count store %v and the parallel reduce %v; want the "+
				"count store only", q, allNodesCountScanBuildCount.Load() != abefore,
				parallelCountScanBuildCount.Load() != pbefore)
		}
		if want := fmt.Sprintf("c=%d", n); len(got) != 1 || got[0] != want {
			t.Errorf("%q = %v, want [%s]", q, got, want)
		}
	}
}

// TestAllNodesCountPushdown_Tombstones proves the O(1) count is bit-identical to a
// full scan after deletions: WalkNodeIDs skips tombstones, so LiveOrder() equals
// the number of rows a bare scan emits.
func TestAllNodesCountPushdown_Tombstones(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	const total = 80
	for i := 0; i < total; i++ {
		k := fmt.Sprintf("n%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	// Tombstone every third node directly via the graph mutator, so WalkNodeIDs
	// skips them and LiveOrder() drops accordingly.
	deleted := 0
	for i := 0; i < total; i += 3 {
		if err := g.RemoveNode(fmt.Sprintf("n%d", i)); err != nil {
			t.Fatalf("g.RemoveNode(fmt.Sprintf(\"n%%d\", i)): %v", err)
		}
		deleted++
	}
	e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	want := countViaScan(t, e)
	if want != int64(total-deleted) {
		t.Fatalf("full-scan live count = %d, want %d live after %d deletions", want, total-deleted, deleted)
	}

	before := allNodesCountScanBuildCount.Load()
	got := drainSortedPS(t, e, `MATCH (n) RETURN count(*) AS c`)
	if allNodesCountScanBuildCount.Load() == before {
		t.Error("O(1) count pushdown did not engage over a tombstoned graph")
	}
	if len(got) != 1 || got[0] != fmt.Sprintf("c=%d", want) {
		t.Errorf("O(1) count over tombstoned graph = %v, want [c=%d] (full-scan count)", got, want)
	}
}

// TestAllNodesCountPushdown_InexactCounterWalksInParallel is rmp #3195's gate.
// While another transaction holds an uncommitted CREATE, the count store cannot
// answer the reader's snapshot and AllNodesCountScan walks every node; above the
// parallel threshold that walk must run through the parallel count reduce, and
// below it, or on a drained substrate, it must not. Every count must equal the
// serial full scan of the same snapshot, which excludes the uncommitted node.
//
// Not parallel: it reads process-global build seams.
func TestAllNodesCountPushdown_InexactCounterWalksInParallel(t *testing.T) {
	const q = `MATCH (n) RETURN count(*) AS c`
	cases := []struct {
		name     string
		n        int
		parallel bool
	}{
		{"aboveThreshold", 4 * psTestThreshold, true},
		{"belowThreshold", psTestThreshold - 10, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := buildPSTestGraph(t, tc.n)
			g.ReclaimNow()
			e := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: psTestThreshold})
			want := []string{fmt.Sprintf("c=%d", tc.n)}

			// Control: a drained substrate answers from the counter and walks nothing.
			before := allNodesCountParallelWalkCount.Load()
			if got := drainSortedPS(t, e, q); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("control count = %v, want %v", got, want)
			}
			if allNodesCountParallelWalkCount.Load() != before {
				t.Fatal("control: the exact counter still ran the parallel walk")
			}

			tx, err := e.BeginTx(context.Background())
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			defer func() { _ = tx.Rollback() }()
			r, err := tx.Exec(`CREATE (x:Item {v: -1})`, nil)
			if err != nil {
				t.Fatalf("uncommitted CREATE: %v", err)
			}
			for r.Next() {
			}
			if err := r.Err(); err != nil {
				t.Fatalf("uncommitted CREATE drain: %v", err)
			}
			_ = r.Close()

			before = allNodesCountParallelWalkCount.Load()
			got := drainSortedPS(t, e, q)
			walked := allNodesCountParallelWalkCount.Load() != before
			if walked != tc.parallel {
				t.Fatalf("inexact counter on %d nodes: parallel walk ran=%v, want %v",
					tc.n, walked, tc.parallel)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("inexact-counter count = %v, want %v", got, want)
			}
			if serial := countViaScan(t, e); serial != int64(tc.n) {
				t.Fatalf("serial scan of the same snapshot = %d, want %d", serial, tc.n)
			}
		})
	}
}
