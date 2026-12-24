//go:build !race

package cypher_test

// date_scalar_alloc_3307_test.go — path-engagement gate for rmp #3307.
//
// TestColumnarAggArgument_DateOnEveryBagTier proves the unboxed filler converts a
// Date exactly as the boxed path does; it would pass just the same if the filler
// went back to re-reading every Date boxed. This gate measures what the two
// routes cannot share: the boxed re-read allocates once more per row. Measured
// on 20 000 Date nodes: 1.00 allocation per row through the box-free Date read,
// 2.00 with the re-read. The ceiling sits between them.
//
// Gated !race because the race detector inflates heap accounting. Layer: short.

import (
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func TestColumnarAggArgument_DateReadUnboxed(t *testing.T) {
	skipAllocationGate(t)
	g := lpgtest.StringFloat64(t)
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	for i := 0; i < allocGateRows; i++ {
		k := "n" + strconv.Itoa(i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeProperty(k, "v", lpg.DateValue(day.AddDate(0, 0, i%500))); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{DisableParallelScan: true})
	const ceiling = 1.5
	if got := allocsPerRow(t, eng, "MATCH (n) RETURN min(n.v) AS a"); got > ceiling {
		t.Fatalf("min(n.v) over Dates: %.2f allocations per row, want <= %.1f: the filler re-reads Dates boxed", got, ceiling)
	}
}
