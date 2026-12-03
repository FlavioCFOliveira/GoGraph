package cypher

// minmax_canonical_tie_test.go — engine-level differential for the canonical
// min/max tie representative (rmp #2124).
//
// Two graphs are built independently with the tied members inserted in opposite
// orders, so their scan orders disagree on which member is first-seen. Each runs
// with the parallel aggregate scan enabled and disabled. All four results must be
// byte-identical AND equal to the canonical representative: before #2124 the
// result followed scan order, so the two graphs disagreed.

import (
	"fmt"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// buildTieGraph builds a graph holding tieFirst, then 118 fillers from filler(i),
// then tieLast, so the insertion (and scan) order of the two tied members is fixed
// by the caller.
func buildTieGraph(t *testing.T, tieFirst, tieLast lpg.PropertyValue, filler func(i int) lpg.PropertyValue) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	addAggNode(t, g, "tie_first", tieFirst, 0)
	for i := 1; i <= 118; i++ {
		addAggNode(t, g, fmt.Sprintf("fill%d", i), filler(i), int64(i%3))
	}
	addAggNode(t, g, "tie_last", tieLast, 0)
	return g
}

func TestMinMax_CanonicalTie_AcrossGraphsAndParallelism(t *testing.T) {
	intV, floatV := lpg.Int64Value(pow2_53), lpg.Float64Value(float64(pow2_53))
	negZero, posZero := lpg.Float64Value(math.Copysign(0, -1)), lpg.Float64Value(0)
	cases := []struct {
		name   string
		a, b   lpg.PropertyValue
		filler func(i int) lpg.PropertyValue
		query  string
		want   string
	}{
		{"min-int-float", intV, floatV, func(i int) lpg.PropertyValue { return lpg.Int64Value(pow2_53 + int64(i)) },
			`MATCH (n) RETURN min(n.v) AS m`, fmt.Sprintf("m=%d", pow2_53)},
		{"max-int-float", intV, floatV, func(i int) lpg.PropertyValue { return lpg.Int64Value(pow2_53 - int64(i)) },
			`MATCH (n) RETURN max(n.v) AS m`, fmt.Sprintf("m=%d", pow2_53)},
		{"min-signed-zero", negZero, posZero, func(i int) lpg.PropertyValue { return lpg.Float64Value(float64(i)) },
			`MATCH (n) RETURN min(n.v) AS m`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var results [][]string
			for _, g := range []*lpg.Graph[string, float64]{
				buildTieGraph(t, tc.a, tc.b, tc.filler),
				buildTieGraph(t, tc.b, tc.a, tc.filler),
			} {
				on, off := engines(g)
				results = append(results, assertAggParallelDiff(t, on, off, tc.query))
			}
			assertEqualRows(t, tc.query, results[0], results[1])
			if tc.want != "" && (len(results[0]) != 1 || results[0][0] != tc.want) {
				t.Fatalf("%s = %v, want %q", tc.query, results[0], tc.want)
			}
		})
	}
}
