package paged_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestAddEdgeAllocs guards task 3527: an autocommit single-edge write on the
// paged engine allocated, besides its transaction handle, a growing slice per
// noted endpoint and relationship, a converted property slice, an escaping
// chain-spiller literal and a sorted label copy per endpoint. Those now live in
// the transaction's pooled scratch; the ceiling fails if they come back.
func TestAddEdgeAllocs(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector")
	}
	g := lpgOf(openKeyed(t))
	for _, k := range []string{"a", "b"} {
		if err := g.SetNodeLabel(k, "U"); err != nil {
			t.Fatal(err)
		}
	}
	v := lpg.Int64Value(7)
	add := func() {
		if err := g.AddEdgeLabeledWithProperty("a", "b", 1, "R", "p", v); err != nil {
			t.Fatal(err)
		}
	}
	for range 16 { // warm the pools
		add()
	}
	// The count is that of the process, so a pass of the background purge that falls into a
	// measurement adds its own: the least of a few is the cost of the write (rmp #4059).
	n := testing.AllocsPerRun(200, add)
	for range 4 {
		n = min(n, testing.AllocsPerRun(200, add))
	}
	t.Logf("AddEdgeLabeledWithProperty: %.1f allocs/op", n)
	if n > addEdgeAllocCeiling {
		t.Fatalf("AddEdgeLabeledWithProperty: %.1f allocs/op, want <= %d", n, addEdgeAllocCeiling)
	}
}

// addEdgeAllocCeiling is the count measured after task 3527 (6: the lpgTx
// handle, the lpg-layer closures and property slice, the commit info) plus a
// margin of one for a pool miss after a GC; before the change it was 13.
const addEdgeAllocCeiling = 7
