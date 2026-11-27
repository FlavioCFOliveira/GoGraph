package cypher

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// leakProbe is a metrics.Backend that counts cypher.result.leaked
// increments so the leak-detector test can assert the finalizer fired.
// Other metric names are ignored.
type leakProbe struct {
	leaked atomic.Uint64
}

func (p *leakProbe) IncCounter(name string, delta uint64) {
	if name == "cypher.result.leaked" {
		p.leaked.Add(delta)
	}
}

func (p *leakProbe) ObserveLatency(string, time.Duration) {}

func (p *leakProbe) SetGauge(string, float64) {}

// withLeakProbe installs a fresh leakProbe, runs fn, then restores
// the default (no-op) backend. It returns the probe so the test can
// inspect counts after fn returns.
func withLeakProbe(t *testing.T, fn func()) *leakProbe {
	t.Helper()
	p := &leakProbe{}
	cmetrics.SetBackend(p)
	t.Cleanup(func() { cmetrics.SetBackend(nil) })
	fn()
	return p
}

// leakSentinel is an object whose only purpose is a finalizer that reports it
// ran. It holds a pointer so it is never a tiny allocation, whose finalizer the
// runtime may delay indefinitely.
type leakSentinel struct{ p *int }

// drainFinalizers settles every Result finalizer owed by garbage that already
// exists, so a count p takes afterwards covers only what becomes garbage later.
//
// Sleeping after runtime.GC does not do this: the finalizer goroutine may not
// have run, and the increments of Results an EARLIER test abandoned then land
// inside the caller's measurement window (rmp #3069, "leak counter delta = 11"
// under -shuffle). The drain is deterministic instead. runtime.GC returns with
// every finalizer of that cycle queued; the finalizer goroutine runs one whole
// queued batch before it takes the next, so once a sentinel queued by a LATER
// cycle has run, every batch queued before it has finished. Each round runs two
// such cycles, and rounds repeat until a round moves p's counter no more, which
// also settles a finalizable object only reachable from another one.
func drainFinalizers(t *testing.T, p *leakProbe) {
	t.Helper()
	for round := 0; round < 10; round++ {
		before := p.leaked.Load()
		for cycle := 0; cycle < 2; cycle++ {
			done := make(chan struct{})
			runtime.SetFinalizer(&leakSentinel{p: new(int)}, func(*leakSentinel) { close(done) })
			runtime.GC()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("a finalizer sentinel did not run within 10 s of a forced GC")
			}
		}
		if p.leaked.Load() == before {
			return
		}
	}
	t.Fatal("Result finalizers kept firing after 10 drain rounds: something is still abandoning Results")
}

// newTinyEngine builds an Engine over a 1-node graph, sufficient for
// the lifecycle tests in this file.
func newTinyEngine(t *testing.T) *Engine {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	if err := g.AddNode("only"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	return NewEngine(g)
}

// TestResult_Close_IsIdempotent confirms Close can be called more
// than once safely — once by the caller and possibly again by the
// finalizer if the caller's flow allowed the GC to enqueue it before
// the explicit Close ran.
func TestResult_Close_IsIdempotent(t *testing.T) {
	t.Parallel()
	eng := newTinyEngine(t)

	res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestResult_Close_DisarmsFinalizer confirms an explicit Close
// prevents the leak counter from being incremented even after a
// forced GC cycle.
//
// The test is NOT parallel: it inspects a global metrics counter
// that other concurrently-running tests in the same binary could
// otherwise advance. We sample the counter before / after our own
// work and assert delta==0.
func TestResult_Close_DisarmsFinalizer(t *testing.T) {
	eng := newTinyEngine(t)

	// Settle the finalizers owed by Results that EARLIER tests in this binary
	// abandoned BEFORE sampling, so their increments are not charged to this test.
	// Not defensive padding — a measured defect: observed on a full-suite `make
	// smoke` run as "leak counter delta = 13 after explicit Close" while the test
	// passed in isolation. A sleep after two forced GCs did not settle them
	// reliably; drainFinalizers does (rmp #3069).
	p := &leakProbe{}
	cmetrics.SetBackend(p)
	t.Cleanup(func() { cmetrics.SetBackend(nil) })
	drainFinalizers(t, p)

	before := p.leaked.Load()
	res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for res.Next() {
		_ = res.Record()
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Drop it and settle every finalizer. Its own must not fire because Close
	// already disarmed it.
	res = nil //nolint:wastedassign // explicit drop to enable collection
	drainFinalizers(t, p)

	if delta := p.leaked.Load() - before; delta != 0 {
		t.Fatalf("leak counter delta = %d after explicit Close; want 0", delta)
	}
}

// TestResult_Finalizer_DetectsLeak confirms the safety-net finalizer
// fires when a caller forgets Close. The test deliberately abandons
// the Result, runs the GC, and checks the leak metric.
func TestResult_Finalizer_DetectsLeak(t *testing.T) {
	// Cannot run in parallel: we share the global metrics backend.
	eng := newTinyEngine(t)

	p := withLeakProbe(t, func() {
		// Run inside a helper closure so the Result becomes unreachable
		// as soon as the helper returns. If we kept the variable in
		// scope, the compiler could legitimately delay collection past
		// our GC calls and the test would flake.
		makeLeak := func() {
			res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			// Drain so the underlying ResultSet is in a quiescent state;
			// we want to test the finalizer, not the cancellation path.
			for res.Next() {
				_ = res.Record()
			}
			// Intentionally NO Close.
		}
		makeLeak()
	})
	drainFinalizers(t, p)

	if got := p.leaked.Load(); got == 0 {
		t.Fatalf("cypher.result.leaked counter not incremented after abandoning Result")
	}
}

// TestResult_Finalizer_BoundedUnderAbruptCancel exercises the
// stress scenario from the task acceptance criterion: many short
// queries opened and abandoned in succession. The leak counter
// must match the abandonment count (no leak goes undetected) and
// the test must complete in bounded time (no deadlock from
// finalizer queue saturation).
func TestResult_Finalizer_BoundedUnderAbruptCancel(t *testing.T) {
	const N = 64
	eng := newTinyEngine(t)

	p := withLeakProbe(t, func() {})
	drainFinalizers(t, p)
	before := p.leaked.Load()
	for i := 0; i < N; i++ {
		func() {
			res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", nil)
			if err != nil {
				t.Fatalf("Run %d: %v", i, err)
			}
			for res.Next() {
				_ = res.Record()
			}
			// Abandon — do not Close.
			_ = res
		}()
	}
	drainFinalizers(t, p)

	// The drain settles every finalizer, so no leak may go undetected.
	if got := p.leaked.Load() - before; got < N {
		t.Fatalf("cypher.result.leaked rose by %d after %d abandoned Results; want >= %d",
			got, N, N)
	}
}

// TestDDLSequences_DoNotLeakAnInternalResult is the regression gate for a defect
// found while fixing rmp #2229: four intra-sequence callers of the DDL operator
// runner discarded the *Result it returned with `_`, so the finalizer armed on
// that Result fired on the next GC and counted a leak against the library's own
// `cypher.result.leaked` metric.
//
// It was invisible in normal use — the statement still succeeded and the caller
// still got exactly one Result to close — and invisible in the test suite except
// as a mysterious non-zero delta in TestResult_Close_DisarmsFinalizer, which
// forces a GC and therefore collects whatever any earlier test left pending.
// That is the failure mode this test replaces with a direct assertion.
//
// CREATE CONSTRAINT was the original reproduction (one leak per statement);
// DROP CONSTRAINT went through the same runner. CREATE INDEX did not, and is
// kept here as the control that already passed.
func TestDDLSequences_DoNotLeakAnInternalResult(t *testing.T) {
	cases := []struct {
		name  string
		stmts []string
	}{
		{"CREATE INDEX (control: never leaked)", []string{
			`CREATE INDEX t_p FOR (n:T) ON (n.p)`,
		}},
		{"CREATE CONSTRAINT UNIQUE", []string{
			`CREATE CONSTRAINT t_p_uniq FOR (n:T) REQUIRE n.p IS UNIQUE`,
		}},
		{"CREATE CONSTRAINT NOT NULL", []string{
			`CREATE CONSTRAINT t_p_nn FOR (n:T) REQUIRE n.p IS NOT NULL`,
		}},
		{"CREATE then DROP CONSTRAINT", []string{
			`CREATE CONSTRAINT t_p_uniq FOR (n:T) REQUIRE n.p IS UNIQUE`,
			`DROP CONSTRAINT t_p_uniq`,
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Not parallel: the leak counter is a process-global metric backend.
			eng := newTinyEngine(t)
			p := withLeakProbe(t, func() {})
			// Settle what earlier tests abandoned before sampling (rmp #3069).
			drainFinalizers(t, p)

			before := p.leaked.Load()
			for _, stmt := range tc.stmts {
				res, err := eng.RunAny(context.Background(), stmt, nil)
				if err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
				for res.Next() {
				}
				if err := res.Err(); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
				if err := res.Close(); err != nil {
					t.Fatalf("%s: close: %v", stmt, err)
				}
			}
			// Settle the finalizer of anything the statement abandoned.
			drainFinalizers(t, p)

			if delta := p.leaked.Load() - before; delta != 0 {
				t.Fatalf("leak counter delta = %d after %d correctly-closed statement(s); want 0. "+
					"A DDL sequence is building an internal Result it never closes — use applyDDLOp, "+
					"which runs the operator for its effect without constructing one", delta, len(tc.stmts))
			}
		})
	}
}

// TestExplicitTx_FailedStatementDoesNotLeakItsResult is the regression gate for a
// product leak found by rmp #3069: ExplicitTx.Exec returned ErrStatementPipeline
// for a statement whose rows failed to materialise and dropped the Result it had
// built without closing it. Every failed statement inside an explicit transaction
// therefore counted one `cypher.result.leaked` and held its engine-wide memory
// charge until a GC ran its finalizer.
func TestExplicitTx_FailedStatementDoesNotLeakItsResult(t *testing.T) {
	ctx := context.Background()
	eng := newTinyEngine(t)
	for _, q := range []string{
		`CREATE CONSTRAINT t_p_uniq FOR (n:T) REQUIRE n.p IS UNIQUE`,
		`CREATE (:T {p: 1})`,
	} {
		res, err := eng.RunAny(ctx, q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: close: %v", q, err)
		}
	}
	p := withLeakProbe(t, func() {})
	drainFinalizers(t, p)
	before := p.leaked.Load()

	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	res, err := tx.ExecAny(`CREATE (:T {p: 1})`, nil)
	var pipe *ErrStatementPipeline
	if !errors.As(err, &pipe) || !errors.Is(err, exec.ErrConstraintViolation) {
		if res != nil {
			_ = res.Close()
		}
		_ = tx.Rollback()
		t.Fatalf("ExecAny of a duplicate under UNIQUE returned (%v, %v); want an "+
			"ErrStatementPipeline wrapping ErrConstraintViolation, the path under test", res, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	drainFinalizers(t, p)

	if delta := p.leaked.Load() - before; delta != 0 {
		t.Fatalf("leak counter delta = %d after one failed statement in an explicit "+
			"transaction; want 0: ExplicitTx.Exec dropped the failed statement's Result "+
			"without closing it", delta)
	}
}
