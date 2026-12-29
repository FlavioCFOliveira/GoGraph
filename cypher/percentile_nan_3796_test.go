package cypher_test

// percentile_nan_3796_test.go — rmp #3796: percentileDisc and percentileCont
// rank NaN above every number, as ORDER BY, min and max do (CIP2016-06-14).
//
// Layer: short.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestPercentileRanksNaNLast_3796(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	for _, c := range [][2]string{
		{"UNWIND [0.0/0.0, 1.0] AS x RETURN percentileDisc(x, 0.0), percentileCont(x, 0.0), min(x)", "1|1|1"},
		{"UNWIND [0.0/0.0, 1.0] AS x RETURN percentileDisc(x, 1.0), percentileCont(x, 1.0)", "NaN|NaN"},
		{"UNWIND [3, 0.0/0.0, 1.0, 2] AS x RETURN percentileDisc(x, 0.5), percentileDisc(x, 0.75), percentileDisc(x, 0.8)", "2|3|NaN"},
		{"UNWIND [0.0/0.0, 0.0/0.0, 3, 1.0, 2] AS x RETURN percentileCont(x, 0.25), percentileCont(x, 0.5), percentileCont(x, 0.6)", "2|3|NaN"},
		{"UNWIND [0.0/0.0] AS x RETURN percentileDisc(x, 0.5), percentileCont(x, 0.5)", "NaN|NaN"},
	} {
		if got := projectionRows(t, eng, c[0]); !slices.Equal(got, []string{c[1]}) {
			t.Errorf("%s = %v, want %s", c[0], got, c[1])
		}
	}
}
