package contention

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// driveSmoke runs a workload's Setup, issues n operations on one goroutine and
// tears it down, failing the test on any error. It is a smoke driver, not a
// measurement: it exists so a workload that stops constructing, or starts
// returning errors on its own fixture, fails in the ordinary test layer instead
// of only being noticed in a multi-minute sweep.
func driveSmoke(t *testing.T, w Workload, n int) {
	t.Helper()
	fx, err := w.Setup(t.TempDir())
	if err != nil {
		t.Fatalf("%s: Setup: %v", w.Name, err)
	}
	t.Cleanup(func() {
		if err := fx.Teardown(); err != nil {
			t.Errorf("%s: teardown: %v", w.Name, err)
		}
	})
	ctx := context.Background()
	for i := range n {
		out, err := runOp(ctx, fx, 0, i)
		if err != nil {
			t.Fatalf("%s: op %d: %v", w.Name, i, err)
		}
		if _, err := fx.Check(0, i, out); err != nil {
			t.Fatalf("%s: check %d: %v", w.Name, i, err)
		}
	}
	if fx.Final != nil {
		if err := fx.Final(); err != nil {
			t.Fatalf("%s: final: %v", w.Name, err)
		}
	}
}

// TestRound2WorkloadsDrive is the construction smoke test for the workloads
// added by rmp #2690. Every one of them reaches a surface no earlier workload
// touched, so a silent construction failure would show up as a MISSING row in
// the sweep rather than as an error, and a missing row reads exactly like a
// surface nobody thought to cover.
func TestRound2WorkloadsDrive(t *testing.T) {
	for _, tc := range []struct {
		w   Workload
		ops int
	}{
		{generationWorkload(), 4096},
		{indexManagerWorkload(), 4096},
		{metricsWorkload(), 4096},
	} {
		t.Run(tc.w.Name, func(t *testing.T) { driveSmoke(t, tc.w, tc.ops) })
	}
}

// TestCeilingArmsNameRealWorkloads is the check that keeps a ceiling ratio
// honest at the cheapest possible price.
//
// A ceiling arm carries the identity of the base workload it replicates, and it
// looks that base up by name. Rename or retire a workload and the arm silently
// becomes [unresolvedArm] — a Workload that still has a name, still appears in
// [ByName], and fails only when a probe already has hours invested in it. This
// test resolves every arm at build time instead, and drives a handful of
// operations through each so a fixture that stopped constructing is caught here
// rather than in the middle of a campaign.
func TestCeilingArmsNameRealWorkloads(t *testing.T) {
	// Two replicas: the smoke drive is a construction check on worker 0, and two
	// still build the replica set rather than a single fixture.
	clampCeilingReplicas(t, 2)
	arms := ceilingArms()
	if len(arms) == 0 {
		t.Fatal("no ceiling arms registered")
	}
	for _, arm := range arms {
		t.Run(arm.Name, func(t *testing.T) {
			requireSoakForLargeFixture(t, arm.Name)
			if arm.Surface == "unresolved ceiling arm" {
				t.Fatalf("%s: names a workload that is not in the registry", arm.Name)
			}
			base, ok := ByName(strings.TrimSuffix(arm.Name, ceilingSuffix))
			if !ok {
				t.Fatalf("%s: base workload %q not found", arm.Name,
					strings.TrimSuffix(arm.Name, ceilingSuffix))
			}
			// An arm that does a different amount of work than its base is not
			// a ceiling for it; the ratio between them would then be partly
			// the op-count difference.
			if arm.Ops != base.Ops {
				t.Errorf("%s: Ops = %d, base %s has %d; a ceiling arm must do the same work",
					arm.Name, arm.Ops, base.Name, base.Ops)
			}
			driveSmoke(t, arm, ceilingArmSmokeOps)
		})
	}
}

// ceilingArmSmokeOps is how many operations the arm smoke test issues. It is
// small: this is a construction check, not a measurement.
const ceilingArmSmokeOps = 64

// TestCeilingArmsAreNotSwept guards the one property that keeps the sweep's
// scaling table a table of things the module actually does: a ceiling arm
// replicates a fixture in a way no caller would, so a sweep that walked one
// would publish a throughput number for a program that does not exist.
func TestCeilingArmsAreNotSwept(t *testing.T) {
	swept := make(map[string]bool)
	for _, w := range All() {
		swept[w.Name] = true
	}
	for _, arm := range ceilingArms() {
		if swept[arm.Name] {
			t.Errorf("%s is in All(); ceiling arms must be reachable only through ByName", arm.Name)
		}
	}
}

// driveSmokeConcurrent runs a workload's Setup once and then issues
// opsPerWorker operations from each of workers goroutines against that ONE
// fixture, failing the test on any error.
//
// It is the concurrent counterpart of [driveSmoke], and the distinction is not
// cosmetic: [driveSmoke] drives a single goroutine, so it cannot reach any
// property that only exists while several of the harness's workers share the
// workload's fixture. It remains a smoke driver, not a measurement.
func driveSmokeConcurrent(t *testing.T, w Workload, workers, opsPerWorker int) {
	t.Helper()
	fx, err := w.Setup(t.TempDir())
	if err != nil {
		t.Fatalf("%s: Setup: %v", w.Name, err)
	}
	t.Cleanup(func() {
		if err := fx.Teardown(); err != nil {
			t.Errorf("%s: teardown: %v", w.Name, err)
		}
	})

	ctx := context.Background()
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range opsPerWorker {
				out, err := runOp(ctx, fx, worker, i)
				if err == nil {
					_, err = fx.Check(worker, i, out)
				}
				if err != nil {
					errs[worker] = err
					return
				}
			}
		}()
	}
	wg.Wait()
	if fx.Final != nil {
		if err := fx.Final(); err != nil {
			t.Errorf("%s: final: %v", w.Name, err)
		}
	}

	for worker, err := range errs {
		if err != nil {
			t.Errorf("%s: worker %d: %v", w.Name, worker, err)
		}
	}
}
