package exec_test

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/exactsum"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestColumnarAgg_Types_3919 feeds the same random columns, of numbers, durations,
// strings and nulls, to the columnar kernels of sum and avg and to the row path. Both
// return the same groups or the same error (rmp #3919). The rows span several chunks,
// and a column starts with one type, so a kernel meets each type with every backing.
func TestColumnarAgg_Types_3919(t *testing.T) {
	rng := testfw.Begin(t).Rand()
	day := expr.NewDuration(0, 1, 0, 500_000_000)
	pools := [][]expr.Value{
		{iv(3), nv()},
		{fv(0.5), nv()},
		{day, nv()},
		{iv(3), fv(0.5)},
		{iv(math.MaxInt64), iv(math.MinInt64), iv(905), nv()},
		{iv(3), day},
		{fv(0.5), day},
		{sv("a"), nv()},
	}
	for name, f := range map[string]funcs.AggregatorFactory{"sum": exactsum.New, "avg": funcs.NewAvgAgg()} {
		failed, passed := 0, 0
		for range 200 {
			// Each group draws from its own pool; most groups hold one type.
			groups := make([][]expr.Value, 1+rng.IntN(3))
			for i := range groups {
				groups[i] = pools[[]int{0, 0, 1, 2, 2, 2, 3, 4, 5, 6, 7}[rng.IntN(11)]]
			}
			rows := make([][]expr.Value, 1+rng.IntN(2500))
			for i := range rows {
				g := rng.IntN(len(groups))
				rows[i] = []expr.Value{iv(int64(g)), groups[g][rng.IntN(len(groups[g]))]}
			}
			want, wantErr := runAgg(t, rows, 2, []int{0}, []funcs.AggregatorFactory{f}, false)
			got, gotErr := runAgg(t, rows, 2, []int{0}, []funcs.AggregatorFactory{f}, true)
			if wantErr != nil || gotErr != nil {
				failed++
				if wantErr == nil || gotErr == nil || wantErr.Error() != gotErr.Error() {
					t.Fatalf("%s: columnar error %v, row error %v", name, gotErr, wantErr)
				}
				continue
			}
			passed++
			assertSameMultiset(t, name, want, got)
		}
		if failed == 0 || passed == 0 {
			t.Errorf("%s: %d inputs refused, %d accepted; want both", name, failed, passed)
		}
	}
}
