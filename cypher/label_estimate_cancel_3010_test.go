package cypher

// label_estimate_cancel_3010_test.go — rmp #3010 and #3011, white-box.
//
// Planner sites that only CHOOSE a plan read an O(1) count (exact, or an upper
// bound under MVCC churn). Sites whose correctness rests on the number — the
// index nested-loop join's coverage proof and the statistics staleness
// denominator — read the exact count, and that read must abandon its MVCC
// correction when the statement is cancelled. A read build memoises one
// corrected bitmap per label for the statement.
//
// Layer: short. Race-clean.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// churnedStatsResolver returns a resolver pinned at a snapshot that sees the
// 200 committed :A nodes of buildRangeSkewGraph, with statistics built and 5000
// more :A nodes created by a transaction left open for the test's life.
func churnedStatsResolver(t *testing.T) *lpgLabelResolver {
	t.Helper()
	g := buildRangeSkewGraph(t, 200, 10)
	on, _ := statsReorderPair(t, g)
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	tx, err := on.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	res, err := tx.Exec("UNWIND range(1, $n) AS i CREATE (:A {x: i})", map[string]expr.Value{"n": expr.IntegerValue(5000)})
	if err != nil {
		t.Fatalf("uncommitted create: %v", err)
	}
	for res.Next() {
	}
	if err := res.Close(); err != nil {
		t.Fatalf("uncommitted create: %v", err)
	}
	return &lpgLabelResolver{g: g.ReadAt(snap), eng: on}
}

func cancelledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// TestLabelEstimates_PlanChoiceIsBoundExactIsCancellable_3010 pins the split.
func TestLabelEstimates_PlanChoiceIsBoundExactIsCancellable_3010(t *testing.T) {
	t.Parallel()
	src := churnedStatsResolver(t)

	// Plan choice: an O(1) estimate the veto accepts, never below the
	// snapshot's 200. The in-memory engine answered it with an upper bound
	// under live history; the paged durable counter answers it exactly.
	e := labelCardinalityEstimate(src, "A")
	if (e.source != estBound && e.source != estExact) || !e.trustworthy() || e.rows < 200 {
		t.Fatalf("plan-choice estimate = %+v, want a trustworthy estBound or estExact >= 200", e)
	}
	if n, ok := estimateLeadingScanRows(&ir.NodeByLabelScan{NodeVar: "a", Label: "A"}, src); !ok || float64(n) != e.rows {
		t.Fatalf("estimateLeadingScanRows = (%d, %v), want the bound %v", n, ok, e.rows)
	}

	// Exact: the snapshot's count when live, the context's error when cancelled.
	if n, err := labelExactRows(context.Background(), src, "A"); err != nil || n != 200 {
		t.Fatalf("labelExactRows = (%d, %v), want (200, nil)", n, err)
	}
	if _, err := labelExactRows(cancelledContext(), src, "A"); !errors.Is(err, context.Canceled) {
		t.Fatalf("labelExactRows on a cancelled context = %v, want context.Canceled", err)
	}
	if _, _, err := exactLeadingScanRows(cancelledContext(), &ir.NodeByLabelScan{NodeVar: "a", Label: "A"}, src); !errors.Is(err, context.Canceled) {
		t.Fatalf("exactLeadingScanRows (index nested-loop coverage) on a cancelled context = %v, want context.Canceled", err)
	}

	// Statistics denominator: exact and cancellable when a statistic exists ...
	pop, err := reorderPopulation(context.Background(), src, src, "A", "x", e)
	if err != nil || !pop.known || pop.n != 200 {
		t.Fatalf("reorderPopulation = (%+v, %v), want a known exact 200", pop, err)
	}
	// Only a bound estimate resolves the population, so only it can observe a
	// cancellation; an exact one is read as N without resolution (below).
	if e.source == estBound {
		if _, err := reorderPopulation(cancelledContext(), src, src, "A", "x", e); !errors.Is(err, context.Canceled) {
			t.Fatalf("reorderPopulation on a cancelled context = %v, want context.Canceled", err)
		}
	}
	// ... and not resolved at all when none does: the providers would never read
	// it, so even a cancelled context costs nothing. A bound drain then reports
	// nothing; an exact one (the paged durable counter) is N itself, read with
	// no resolution whether or not a statistic exists (rmp #2771).
	pop, err = reorderPopulation(cancelledContext(), src, src, "A", "no_such_property", e)
	switch {
	case err != nil:
		t.Fatalf("reorderPopulation without a statistic on a cancelled context: %v, want no error", err)
	case e.source == estBound && pop.known:
		t.Fatalf("reorderPopulation without a statistic over a bound drain = %+v, want unknown", pop)
	case e.source == estExact && (!pop.known || pop.n != e.rows):
		t.Fatalf("reorderPopulation without a statistic over an exact drain = %+v, want the drain's %v", pop, e.rows)
	}
	// An exact drain is still read as N, with no resolution.
	pop, err = reorderPopulation(cancelledContext(), src, src, "A", "x", estimate{rows: 7, source: estExact})
	if err != nil || !pop.known || pop.n != 7 {
		t.Fatalf("reorderPopulation with an exact drain = (%+v, %v), want a known 7", pop, err)
	}
}
