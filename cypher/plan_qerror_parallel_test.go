package cypher

// plan_qerror_parallel_test.go — the morsel-parallel tier carries its fused
// Selection's estimate, so PROFILE shows it and scores its q-error (rmp #3526,
// user decision D622).
//
// Before the fix, a filtered query over a label above the parallel-scan threshold
// planned one ParallelScanProject claimed by the Projection it replaces, with an
// empty estimate. No operator carried the Selection's figure, so EXPLAIN and
// PROFILE showed none and the q-error instrument scored nothing: measured on
// examples/31_metrics_observability at -services 100000, a 4x miss on a tracked,
// trusted statistic produced no cypher.stats.qerror.high sample.

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// qerrParallelThreshold puts the parallel tier well below the fixture's 1302 live
// :Person nodes, so the fused leaf is planned without a 50 000-node graph.
const qerrParallelThreshold = 100

// qerrProfileTable is [qerrProfile] that also returns the rendered table.
//
// The backend is global, so this must never run under t.Parallel.
func qerrProfileTable(t *testing.T, e *Engine, q string) (string, []float64, uint64) {
	t.Helper()
	s := &qerrSink{}
	metrics.SetBackend(s)
	defer metrics.SetBackend(nil)
	table, err := e.ProfileTable(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("ProfileTable(%q): %v", q, err)
	}
	got, high := s.read()
	return table, got, high
}

// qerrTableCells returns the trimmed cells of the first table row whose operator
// cell starts with op, and false when there is none.
func qerrTableCells(table, op string) ([]string, bool) {
	for _, l := range strings.Split(table, "\n") {
		parts := strings.Split(l, "|")
		if len(parts) < 3 {
			continue
		}
		cells := make([]string, 0, len(parts)-2)
		for _, p := range parts[1 : len(parts)-1] {
			cells = append(cells, strings.TrimSpace(p))
		}
		if strings.HasPrefix(cells[0], op) {
			return cells, true
		}
	}
	return nil, false
}

func TestQError_AParallelLeafScoresItsFusedSelection(t *testing.T) {
	e, hotAfter := seedStaleMCVGraphWith(t, &EngineOptions{ParallelScanThreshold: qerrParallelThreshold})
	const q = "MATCH (p:Person) WHERE p.grp = 'hot' RETURN p"
	table, got, high := qerrProfileTable(t, e, q)

	cells, ok := qerrTableCells(table, "ParallelScanProject")
	if !ok {
		t.Fatalf("PROFILE of %q did not plan a ParallelScanProject at threshold %d; the "+
			"gate below would test the serial Filter instead:\n%s", q, qerrParallelThreshold, table)
	}
	// Columns: Operator, Est.Rows, Rows, … — Est.Rows exists only when some operator
	// carries an estimate, which before the fix none did.
	if len(cells) < 3 || cells[1] != "100" || cells[2] != "2" {
		t.Errorf("the ParallelScanProject row is %q, want Est.Rows 100 (the stale "+
			"most-common-value count of its fused Selection) beside Rows %d:\n%s",
			cells, hotAfter, table)
	}

	// One operator, so one sample: the leaf, scored with the Selection's estimate.
	s := qerrOnly(t, got, q)
	const wantQ = float64(staleMCVHot) / float64(staleMCVRemain)
	if !qerrNear(s, wantQ) {
		t.Errorf("the parallel leaf's q-error is %v, want %v (%d predicted, %d returned)",
			s, wantQ, staleMCVHot, hotAfter)
	}
	if high != 1 {
		t.Errorf("%s = %d, want 1", statsMetricQErrorHigh, high)
	}
	if n := e.StatsMisestimatedPairs(); n != 1 {
		t.Errorf("StatsMisestimatedPairs = %d, want 1 — the miss is attributable to the "+
			"(Person, grp) statistic the fused Selection read", n)
	}
}

// TestQError_AParallelLeafWithoutASelectionStaysUnclaimed holds the boundary of
// the claim: with no WHERE there is no fused Selection, the leaf is claimed by the
// Projection it replaces, which carries no estimate, and nothing is scored.
func TestQError_AParallelLeafWithoutASelectionStaysUnclaimed(t *testing.T) {
	e, _ := seedStaleMCVGraphWith(t, &EngineOptions{ParallelScanThreshold: qerrParallelThreshold})
	const q = "MATCH (p:Person) RETURN p"
	table, got, high := qerrProfileTable(t, e, q)
	if _, ok := qerrTableCells(table, "ParallelScanProject"); !ok {
		t.Fatalf("PROFILE of %q did not plan a ParallelScanProject:\n%s", q, table)
	}
	if len(got) != 0 || high != 0 {
		t.Errorf("PROFILE of %q emitted samples %v (high=%d), want none: the leaf has no "+
			"fused Selection and its Projection carries no estimate", q, got, high)
	}
	if strings.Contains(table, "Est.Rows") {
		t.Errorf("an Est.Rows column appeared with no estimated operator:\n%s", table)
	}
}
