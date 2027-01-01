//go:build soak

package model

import (
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// soakRegenNodes is the store size of TestRegen_SoakMillionNodes.
const soakRegenNodes = 1_000_000

// soakHeapBudget bounds the bytes VerifyRegen may allocate on the million-node
// store: its memory must not grow with a per-node model.
const soakHeapBudget = 64 << 20

// TestRegen_SoakMillionNodes writes versions 1 and 2 of a 1 000 000-node
// regenerated store and verifies version 2, requiring the verification to
// allocate less than 64 MiB in total (runtime.MemStats.TotalAlloc, which bounds
// the additional heap it can need, background engine goroutines included).
func TestRegen_SoakMillionNodes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openEngine(t, env)
	rg := NewRegen(r.Uint64())
	for v := uint64(1); v <= 2; v++ {
		if err := ApplyRegen(ctx, g, rg, soakRegenNodes, v); err != nil {
			t.Fatal(err)
		}
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	err := VerifyRegen(ctx, g, snap, rg, soakRegenNodes, 2)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	heapDelta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("VerifyRegen of %d nodes: allocated %d B in total, HeapAlloc %+d B (before %d B, after %d B, no GC in between), %d GC cycles",
		soakRegenNodes, alloc, heapDelta, before.HeapAlloc, after.HeapAlloc, after.NumGC-before.NumGC)
	if alloc >= soakHeapBudget {
		t.Fatalf("VerifyRegen allocated %d B, budget %d B", alloc, soakHeapBudget)
	}
}
