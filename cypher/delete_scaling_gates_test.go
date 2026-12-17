//go:build !race

package cypher_test

// delete_scaling_gates_test.go — the rmp #2400 / #2418 cycle gates and their
// power control. What they guard, why the gated statistic is the allocation
// ratio and why they must not run in parallel is in delete_scaling_test.go.
//
// Layer: short, uninstrumented build only (`//go:build !race`). The gated
// statistic is allocation volume, which the race detector changes (it disables
// the tiny allocator), and the race detector multiplies the paged engine's
// write path about 41x: the three gates took 348 s under -race against 3.6 s
// without it (rmp #3597). The Makefile's test-uninstrumented phase runs this
// package without the race detector on every `make ci`, so the gates and their
// power control still gate every push, together.

import (
	"testing"
	"time"
)

func cpuOf(s []cycleSample) []time.Duration {
	out := make([]time.Duration, len(s))
	for i, c := range s {
		out[i] = c.cpu
	}
	return out
}

func allocOf(s []cycleSample) []uint64 {
	out := make([]uint64, len(s))
	for i, c := range s {
		out[i] = c.alloc
	}
	return out
}

// allocRatio is THE gated statistic (rmp #2589): the bytes the last wipe
// allocated over the bytes the first did.
func allocRatio(v []uint64) float64 {
	return float64(v[len(v)-1]) / float64(v[0])
}

// TestDeleteDoesNotDegradeAcrossCycles is the rmp #2400 gate: wiping a fixed
// number of nodes must cost the same however many nodes were deleted before it.
//
// Deliberately NOT parallel — see the file header.
func TestDeleteDoesNotDegradeAcrossCycles(t *testing.T) {
	got := deleteCycles(t, 20_000, 5_000, 6, false, false)
	alloc, cpu, wall := allocOf(got), cpuOf(got), wallOf(got)
	r := allocRatio(alloc)
	if r > maxCycleRatio {
		t.Fatalf("DELETE wipe ALLOCATION grew %.2fx from the first cycle to the last (limit %.1fx); "+
			"per-cycle bytes %v. Allocation volume cannot be moved by machine load, so this is the "+
			"engine (rmp #2589). Diagnostics: CPU %v, wall %v", r, maxCycleRatio, alloc, cpu, wall)
	}
	t.Logf("DELETE per-cycle alloc %v (last/first %.2fx); CPU %v (%.2fx); wall %v (%.2fx)",
		alloc, r, cpu, ratio(cpu), wall, ratio(wall))
}

// TestDetachDeleteDoesNotDegradeAcrossCycles is the same gate for nodes that
// carry relationships — the question section 8 of the assessment left open
// (rmp #2418). It degraded identically before the fix: 107 ms rising to 503 ms
// across five cycles.
//
// Deliberately NOT parallel — see the file header.
func TestDetachDeleteDoesNotDegradeAcrossCycles(t *testing.T) {
	got := deleteCycles(t, 5_000, 1_000, 6, true, false)
	alloc, cpu, wall := allocOf(got), cpuOf(got), wallOf(got)
	r := allocRatio(alloc)
	if r > maxCycleRatio {
		t.Fatalf("DETACH DELETE wipe ALLOCATION grew %.2fx from the first cycle to the last "+
			"(limit %.1fx); per-cycle bytes %v. Diagnostics: CPU %v, wall %v",
			r, maxCycleRatio, alloc, cpu, wall)
	}
	t.Logf("DETACH DELETE per-cycle alloc %v (last/first %.2fx); CPU %v (%.2fx); wall %v (%.2fx)",
		alloc, r, cpu, ratio(cpu), wall, ratio(wall))
}

// TestDeleteCycleGateDetectsDegradation is the power control for the two gates
// above: it runs the SAME statistic, on the same instrument, over a workload
// that is engineered to degrade, and requires the gate to FIRE.
//
// Without it the two gates are unfalsifiable in a green tree — the engine is
// flat, the pre-fix build cannot be rebuilt, and a gate that has quietly lost
// its power reads exactly like a gate that is passing. Cycle i wipes i×2 000
// nodes, so the last cycle does 6x the first cycle's work. Measured against the
// 2.5x threshold over five idle runs, the CPU ratio lands in 6.48x–6.77x (wall
// 6.34x–6.59x); under 300 competing CPU-bound processes on the same 10-core host
// it falls to 5.82x, and under a load ramped up during the run it rises to 8.80x.
// The margin over the threshold is therefore at least 2.3x in every regime
// measured, and the control has never come within 3.3x of passing.
//
// A failure here means the short-layer gates can no longer see a
// pre-fix-shaped regression, which is worse than a flaky gate: FIX THE GATE,
// do not delete this test.
//
// Deliberately NOT parallel — see the file header.
func TestDeleteCycleGateDetectsDegradation(t *testing.T) {
	// Guarded for the MIRROR reason to the two gates above, and it must be
	// guarded with them or the pair becomes incoherent: this control requires the
	// ratio to EXCEED the threshold, so where load inflates the gates' ratios it
	// can equally compress this one below the floor it needs (rmp #2589). A
	// control that fires or not according to machine load proves nothing about
	// the gates' power either way.
	got := deleteCycles(t, 2_000, 1_000, 6, true, true)
	alloc, cpu, wall := allocOf(got), cpuOf(got), wallOf(got)
	r := allocRatio(alloc)
	if r <= maxCycleRatio {
		t.Fatalf("a workload doing 6x more work in its last cycle than its first moved the ALLOCATION "+
			"ratio only %.2fx, which the %.1fx gate PASSES: the delete-scaling gates have lost their "+
			"power; per-cycle bytes %v. Diagnostics: CPU %v, wall %v",
			r, maxCycleRatio, alloc, cpu, wall)
	}
	t.Logf("degrading control: per-cycle alloc %v (last/first %.2fx, gate %.1fx); CPU %v (%.2fx); wall %v",
		alloc, r, maxCycleRatio, cpu, ratio(cpu), wall)
}
