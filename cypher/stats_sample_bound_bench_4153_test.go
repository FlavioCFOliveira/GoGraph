package cypher

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// BenchmarkJoinReorderSampled runs the statement of rmp #4153 over 1,000,000 :A, of which 3 have x = 1, and 1,000 :B, after a
// refresh that reads a sample of the pages. In the written order it takes minutes.
func BenchmarkJoinReorderSampled(b *testing.B) {
	testlayers.RequireSoak(b)
	e := NewEngine(buildSkewGraph(b, 1_000_000, 1_000, 3))
	refreshStats(b, e)
	b.ReportAllocs()
	for b.Loop() {
		res, err := e.Run(b.Context(), "MATCH (b:B), (a:A {x: 1}) RETURN a.x AS ax, b.y AS bv", nil)
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for res.Next() {
			n++
		}
		if err := res.Err(); err != nil {
			b.Fatal(err)
		}
		if err := res.Close(); err != nil {
			b.Fatal(err)
		}
		if n != 3_000 {
			b.Fatalf("%d rows, want 3,000", n)
		}
	}
}
