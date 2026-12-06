package lpg

// new_bench_test.go — the fixed construction cost of an empty graph (rmp #3168).
//
// Every graph pays [New] once, whatever it later holds, so on a workload of
// many small graphs — the openCypher TCK runs one per scenario, the shape
// generators one per shape — that fixed cost dominates. This benchmark
// measures exactly that cost and nothing else: no node, edge or read.
//
// Layer: short (bench; skipped unless -bench is set).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// BenchmarkNew measures the time and memory one empty graph costs to build.
// [testing.B.Loop] keeps the call from being optimised away.
func BenchmarkNew(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		New[string, float64](adjlist.Config{})
	}
}
