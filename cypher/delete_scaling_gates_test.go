//go:build !race

package cypher_test

// delete_scaling_gates_test.go — the rmp #2400 / #2418 cycle gates and their
// power control. What they guard, why the gated statistic is the allocation
// ratio and why each runs in a process of its own is in delete_scaling_test.go.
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

	"github.com/FlavioCFOliveira/GoGraph/cypher"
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

func processOf(s []cycleSample) []uint64 {
	out := make([]uint64, len(s))
	for i, c := range s {
		out[i] = c.process
	}
	return out
}

// allocRatio is THE gated statistic (rmp #2589): the bytes the last wipe
// allocated over the mean of the first half of the wipes, each counted by
// [wipeAlloc], so that the engine's background goroutines do not move it (rmp #3829).
// Not over the first wipe alone: the first ones may allocate up to a quarter less than
// those that follow, which are equal (rmp #3623). Not over the most of them: a cost that
// grows with every cycle then only doubles, less the fixed cost of a wipe, which left the
// control below a tenth of room.
func allocRatio(v []uint64) float64 {
	half := v[:len(v)/2]
	var sum uint64
	for _, b := range half {
		sum += b
	}
	return float64(v[len(v)-1]) * float64(len(half)) / float64(sum)
}

// TestDeleteDoesNotDegradeAcrossCycles is the rmp #2400 gate: wiping a fixed
// number of nodes must cost the same however many nodes were deleted before it.
func TestDeleteDoesNotDegradeAcrossCycles(t *testing.T) {
	t.Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	got := deleteCycles(t, 5_000, 1_250, 6, false, false, true)
	alloc, cpu, wall := allocOf(got), cpuOf(got), wallOf(got)
	r := allocRatio(alloc)
	if r > maxAllocRatio {
		t.Fatalf("DELETE wipe ALLOCATION grew %.2fx from the first cycles to the last (limit %.1fx); "+
			"per-cycle bytes %v. The bytes the wipe itself allocates cannot be moved by machine load, so this is the "+
			"engine (rmp #2589). Diagnostics: process bytes %v, CPU %v, wall %v", r, maxAllocRatio, alloc, processOf(got), cpu, wall)
	}
	t.Logf("DELETE per-cycle alloc %v (last/first half %.2fx); CPU %v (%.2fx); wall %v (%.2fx)",
		alloc, r, cpu, ratio(cpu), wall, ratio(wall))
}

// TestDetachDeleteDoesNotDegradeAcrossCycles is the same gate for nodes that
// carry relationships — the question section 8 of the assessment left open
// (rmp #2418). It degraded identically before the fix: 107 ms rising to 503 ms
// across five cycles.
func TestDetachDeleteDoesNotDegradeAcrossCycles(t *testing.T) {
	t.Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	got := deleteCycles(t, 5_000, 1_000, 6, true, false, true)
	alloc, cpu, wall := allocOf(got), cpuOf(got), wallOf(got)
	r := allocRatio(alloc)
	if r > maxAllocRatio {
		t.Fatalf("DETACH DELETE wipe ALLOCATION grew %.2fx from the first cycles to the last "+
			"(limit %.1fx); per-cycle bytes %v. Diagnostics: process bytes %v, CPU %v, wall %v",
			r, maxAllocRatio, alloc, processOf(got), cpu, wall)
	}
	t.Logf("DETACH DELETE per-cycle alloc %v (last/first half %.2fx); CPU %v (%.2fx); wall %v (%.2fx)",
		alloc, r, cpu, ratio(cpu), wall, ratio(wall))
}

// TestDeleteCycleGateDetectsDegradation is the power control for the two gates
// above: it runs the SAME statistic, on the same instrument, over a workload
// that is engineered to degrade, and requires the gate to FIRE.
//
// Without it the two gates are unfalsifiable in a green tree — the engine is
// flat, the pre-fix build cannot be rebuilt, and a gate that has quietly lost
// its power reads exactly like a gate that is passing. Cycle i wipes i×4 000
// nodes, so the last cycle does 6x the first cycle's work. The bytes the wipe
// allocates grow less than that, because each cycle also has a fixed cost: the
// ratio was 2.31 to 2.72 over 13 runs on a loaded host, against 0.98 to 1.28 for
// the healthy gates.
//
// A failure here means the short-layer gates can no longer see a
// pre-fix-shaped regression, which is worse than a flaky gate: FIX THE GATE,
// do not delete this test.
func TestDeleteCycleGateDetectsDegradation(t *testing.T) {
	t.Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	got := deleteCycles(t, 4_000, 2_000, 6, true, true, true)
	alloc, cpu, wall := allocOf(got), cpuOf(got), wallOf(got)
	r := allocRatio(alloc)
	if r <= maxAllocRatio {
		t.Fatalf("a workload doing 6x more work in its last cycle than its first moved the ALLOCATION "+
			"ratio only %.2fx, which the %.1fx gate PASSES: the delete-scaling gates have lost their "+
			"power; per-cycle bytes %v. Diagnostics: process bytes %v, CPU %v, wall %v",
			r, maxAllocRatio, alloc, processOf(got), cpu, wall)
	}
	t.Logf("degrading control: per-cycle alloc %v (last/first half %.2fx, gate %.1fx); CPU %v (%.2fx); wall %v",
		alloc, r, maxAllocRatio, cpu, ratio(cpu), wall)
}
