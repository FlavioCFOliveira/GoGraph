package cypher_test

// plan_cancel_churn_3010_test.go — rmp #3010 and #3011.
//
// Under heavy uncommitted churn in a label, planning a statement over it used to
// run a full MVCC correction of the label bitmap per plan site — only to read
// its cardinality — and no part of it observed the statement's context. Example
// 37's L17 measured a statement cancelled 2 ms in returning ~86 ms later (~670 ms
// under the race detector). Each scan's Init then repeated the correction, and
// an Apply re-Inits its inner scan once per outer row.
//
// Layer: short. Race-clean.

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// cancelAfterFirstCheck reports no error to the statement's opening context
// check and context.Canceled to every later one, so the cancellation lands
// deterministically AFTER Run has accepted the statement and BEFORE it plans.
type cancelAfterFirstCheck struct {
	context.Context //nolint:containedctx // the type IS a context: it overrides Err only
	calls           atomic.Int32
}

func (c *cancelAfterFirstCheck) Err() error {
	if c.calls.Add(1) > 1 {
		return context.Canceled
	}
	return nil
}

// churnedEngine returns a graph and an engine over it, whose label :P holds `committed` committed
// nodes and holders x perHolder more created by transactions left open until the
// test ends.
func churnedEngine(t *testing.T, committed, holders, perHolder int) (*lpg.Graph[string, float64], *cypher.Engine) {
	t.Helper()
	ctx := context.Background()
	g := lpgtest.StringFloat64(t)
	e := cypher.NewEngine(g)
	if _, err := e.RunAny(ctx, "UNWIND range(1, $n) AS i CREATE (:P {i: i})", map[string]any{"n": committed}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for range holders {
		tx, err := e.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		res, err := tx.Exec("UNWIND range(1, $n) AS i CREATE (:P {i: -i})",
			map[string]expr.Value{"n": expr.IntegerValue(int64(perHolder))})
		if err != nil {
			t.Fatalf("uncommitted create: %v", err)
		}
		for res.Next() {
		}
		if err := res.Close(); err != nil {
			t.Fatalf("uncommitted create: %v", err)
		}
	}
	return g, e
}

// TestPlanning_UnderChurn_DoesNoLabelCorrection_3010 is the regression gate for
// rmp #3010. A statement cancelled after Run accepted it must return the context
// error without planning paying for any MVCC correction of :P.
//
// The observable is the pages the statement reads. One correction of :P is the
// scan of the label's token index with a recheck of every candidate, uncommitted
// ones included, so it reads at least one page for each of them. The test measures
// one such scan and allows the statement half of it (rmp #4155). Planning itself
// reads O(1) counts. Purge can read pages meanwhile, so each figure is the least
// of several.
func TestPlanning_UnderChurn_DoesNoLabelCorrection_3010(t *testing.T) {
	t.Parallel()
	const committed, holders, perHolder = 300, 8, 500
	g, e := churnedEngine(t, committed, holders, perHolder)
	pager := g.Backend().(*paged.Graph[string, float64]).Components().Pager
	fewestPages := func(f func()) uint64 {
		fewest := uint64(math.MaxUint64)
		for range 5 {
			before := pager.Stats()
			f()
			after := pager.Stats()
			fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
		}
		return fewest
	}

	correction := fewestPages(func() {
		snap := g.BeginRead()
		defer g.EndRead(snap)
		ps := g.ReadAt(snap).Paged().(exec.PagedSource)
		label, ok, err := ps.PagedTokens().Lookup(t.Context(), record.TokenLabel, "P")
		if err != nil || !ok {
			t.Fatalf("token of :P: %v, %v", ok, err)
		}
		lc := ps.PagedKernel().LabelScanCursor()
		defer lc.Close()
		lc.InitLabel(t.Context(), ps.PagedSnapshot(), label, 0, 0)
		n := 0
		for lc.Next() {
			n++
		}
		if err := lc.Err(); err != nil || n != committed {
			t.Fatalf("the scan of :P gives %d nodes (%v), want %d", n, err, committed)
		}
	})
	if correction < holders*perHolder {
		t.Fatalf("one correction of :P reads %d pages for %d uncommitted nodes: the gate below would say nothing",
			correction, holders*perHolder)
	}

	const q = "MATCH (a:P), (b:P) RETURN count(*) AS c"
	// Warm the plan cache so the measurement does not include parsing.
	warm, err := e.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	_ = warm.Close()
	got := fewestPages(func() {
		c := &cancelAfterFirstCheck{Context: context.Background()}
		res, err := e.Run(c, q, nil)
		if err == nil {
			for res.Next() {
			}
			err = res.Err()
			_ = res.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
		if c.calls.Load() < 2 {
			t.Fatalf("the context was read %d time(s): the cancellation never landed", c.calls.Load())
		}
	})
	// A correction that stops at the cancellation is not in that figure, but a statement that
	// is not cancelled pays for it. EXPLAIN plans the statement and does not run it.
	planned := fewestPages(func() {
		res, err := e.Run(context.Background(), "EXPLAIN "+q, nil)
		if err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		_ = res.Close()
	})
	t.Logf("cancelled statement read %d pages, its plan %d, one correction of :P reads %d", got, planned, correction)
	if got >= correction/2 || planned >= correction/2 {
		t.Fatalf("the cancelled statement read %d pages and its plan %d, at least half of one MVCC correction "+
			"of :P (%d pages): planning corrected the label bitmap", got, planned, correction)
	}
}

// TestCartesianOverChurnedLabel_ResultUnchanged_3011 pins the answer of the
// shape whose inner scan is re-Initialised once per outer row, under churn: the
// per-statement memo (rmp #3011) must not change it, and uncommitted nodes stay
// invisible to it.
func TestCartesianOverChurnedLabel_ResultUnchanged_3011(t *testing.T) {
	t.Parallel()
	const committed = 200
	_, e := churnedEngine(t, committed, 4, 1000)
	for _, q := range []string{
		"MATCH (a:P), (b:P) RETURN count(*) AS c",
		"MATCH (a:P), (b:P) WHERE a.i < b.i RETURN count(*) AS c",
		"MATCH (n:P) RETURN count(n) AS c",
	} {
		res, err := e.Run(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var got int64 = -1
		for res.Next() {
			v, ok := res.Record()["c"].(expr.IntegerValue)
			if !ok {
				t.Fatalf("%s: c is %T, want an integer", q, res.Record()["c"])
			}
			got = int64(v)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var want int64
		switch q {
		case "MATCH (n:P) RETURN count(n) AS c":
			want = committed
		case "MATCH (a:P), (b:P) RETURN count(*) AS c":
			want = committed * committed
		default:
			want = committed * (committed - 1) / 2
		}
		if got != want {
			t.Fatalf("%s = %d, want %d", q, got, want)
		}
	}
}
