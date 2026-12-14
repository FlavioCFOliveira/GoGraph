package sim

// metrics_required_test.go — the wiring and the falsifiability proofs for the
// per-scenario required-counters declarations (rmp #2479).
//
// Each arm follows the standing structure rmp #2470/#2472 fixed:
//
//   - the SEPARATE shape-only non-vacuity gate runs FIRST
//     ([CheckCounterDeclShape]). It reads no run and asks only whether the
//     declaration could ever have failed;
//   - the VERDICT ([ScenarioCounterDecl.Check]) is unconditional;
//   - the WITNESS — what the run actually emitted — is logged with t.Logf and
//     never asserted, so a scheduling or seed detail cannot fail the run.
//
// None of these tests calls t.Parallel: they install the GLOBAL metrics sink (as
// the group-commit and db-teardown oracles do), so they must not run beside other
// metrics-emitting work.

import (
	"context"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// adjudicateCounterDecl runs the shape gate, then the verdict, then logs the
// witness. It is the shared body of every arm below.
func adjudicateCounterDecl(t *testing.T, decl ScenarioCounterDecl, obs MetricsObservation) {
	t.Helper()

	// Non-vacuity FIRST, and about the DECLARATION rather than about the run: a
	// declaration that could not have failed makes the verdict below meaningless
	// however the run went.
	if v := CheckCounterDeclShape(decl); len(v) > 0 {
		for _, viol := range v {
			t.Errorf("declaration shape: %s", viol)
		}
		t.Fatalf("the declaration for %s proves nothing; the verdict below would be meaningless", decl.Scenario)
	}

	// The verdict, unconditional.
	for _, viol := range decl.Check(obs) {
		t.Errorf("required counters: %s", viol)
	}

	// Witness only.
	t.Logf("witness: %s", decl)
	t.Logf("witness: observed %s", obs)
}

// declFor returns the registered declaration for a scenario key, failing the test
// when the registry does not carry one — so a declaration deleted from
// [ScenarioCounterDecls] fails loudly instead of silently skipping its arm.
func declFor(t *testing.T, scenario string) ScenarioCounterDecl {
	t.Helper()
	for _, d := range ScenarioCounterDecls() {
		if d.Scenario == scenario {
			return d
		}
	}
	t.Fatalf("no required-counters declaration registered for %q", scenario)
	return ScenarioCounterDecl{}
}

// observeScenarioRun drives a registered [Scenario] at its default seed under the
// recording sink and returns what it emitted. The scenario's own report is
// LOGGED, not asserted: the scenario's verdict is already adjudicated by its own
// test, and this arm is about coverage.
func observeScenarioRun(t *testing.T, sc *Scenario) MetricsObservation {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var report *SimReport
	obs, err := ObserveMetrics(func() error {
		var rerr error
		report, rerr = sc.Run(ctx, sc.DefaultSeed)
		return rerr
	})
	if err != nil {
		t.Fatalf("%s run error: %v", sc.Name, err)
	}
	if report != nil {
		t.Fatalf("%s reported a violation:\n%s", sc.Name, report)
	}
	return obs
}

// -----------------------------------------------------------------------------
// The declared arms
// -----------------------------------------------------------------------------

// TestMetricsRequiredCounters_ShapeGateHoldsForEveryDeclaration runs the
// shape-only non-vacuity gate over the WHOLE registry, so a declaration that
// could never fail is caught even if its own arm is not run.
func TestMetricsRequiredCounters_ShapeGateHoldsForEveryDeclaration(t *testing.T) {
	decls := ScenarioCounterDecls()
	if len(decls) == 0 {
		t.Fatal("the required-counters registry is empty")
	}
	seen := make(map[string]struct{}, len(decls))
	for _, d := range decls {
		if _, dup := seen[d.Scenario]; dup {
			t.Errorf("scenario %q is declared twice", d.Scenario)
		}
		seen[d.Scenario] = struct{}{}
		for _, v := range CheckCounterDeclShape(d) {
			t.Errorf("%s", v)
		}
		t.Logf("witness: %s", d)
	}
}

// TestMetricsRequiredCounters_DBTeardownFaultOnClose adjudicates the db-teardown
// fault arm. [RunDBTeardown] installs the sink itself, so the observation is read
// off its evidence rather than through [ObserveMetrics] — nesting the two would
// clobber the inner sink.
func TestMetricsRequiredCounters_DBTeardownFaultOnClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	ev, err := RunDBTeardown(context.Background(), DBTeardownConfig{
		Seed:         0x2479_FA0_17ED,
		Arm:          ArmDBTeardownConcurrentClosers,
		Closers:      dbTeardownClosers,
		FaultOnClose: true,
	})
	if err != nil {
		t.Fatalf("RunDBTeardown(fault-on-close): %v", err)
	}
	adjudicateCounterDecl(t, declFor(t, DeclDBTeardownFaultOnClose), ev.Counters)
}

// -----------------------------------------------------------------------------
// Falsifiability: withdraw the fault and the declaration must fire
// -----------------------------------------------------------------------------

// requireDeclFires asserts that a declaration reports a violation naming every
// counter it requires. It is the shape a disable-a-fault proof takes: the point
// is not merely that SOMETHING failed, but that the specific declared counters
// are the ones reported missing.
func requireDeclFires(t *testing.T, decl ScenarioCounterDecl, obs MetricsObservation) {
	t.Helper()
	v := decl.Check(obs)
	if len(v) == 0 {
		t.Fatalf("%s: the declaration was SATISFIED with the fault withheld — it is not load-bearing (observed %s)",
			decl.Scenario, obs)
	}
	if len(v) != len(decl.Required) {
		t.Errorf("%s: %d of %d declared counters fired with the fault withheld; every one of them should have",
			decl.Scenario, len(v), len(decl.Required))
	}
	for _, viol := range v {
		t.Logf("witness: with the fault withheld, %s", viol)
	}
}

// TestMetricsRequiredCounters_DBTeardownCleanArmWithdrawsTheFault is the second
// disable-a-fault proof, on a different scenario. The identical teardown with
// FaultOnClose withheld moves neither declared counter, so the declaration fires.
func TestMetricsRequiredCounters_DBTeardownCleanArmWithdrawsTheFault(t *testing.T) {
	defer goleak.VerifyNone(t)

	ev, err := RunDBTeardown(context.Background(), DBTeardownConfig{
		Seed:         0x2479_C1EA_11,
		Arm:          ArmDBTeardownConcurrentClosers,
		Closers:      dbTeardownClosers,
		FaultOnClose: false,
	})
	if err != nil {
		t.Fatalf("RunDBTeardown(clean control): %v", err)
	}
	if !ev.CloseErrNil {
		t.Fatalf("the control teardown published %q: it is not the clean arm it claims to be", ev.CloseErr)
	}
	requireDeclFires(t, declFor(t, DeclDBTeardownFaultOnClose), ev.Counters)
}
