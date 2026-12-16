package query

// range_numeric_order_internal_test.go — white-box regression cover for the
// unified numeric range comparison (task #2600): compareValues implements ONE
// numeric order across INTEGER and FLOAT, and implements it EXACTLY — the pair
// the openCypher TCK uses to forbid a float64 promotion is kept distinct. The
// retired in-memory engine's seek-arm proofs (numericSeekBound, spy indexes)
// went with that engine (task 3532).

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// The two int64 values the openCypher TCK uses to pin that a large-integer
// comparison must NOT be performed in float64: both round to 2^62, so any
// implementation that widens the integer reports them equal.
const (
	tckBigIntA int64 = 4611686018427387905 // 2^62 + 1
	tckBigIntB int64 = 4611686018427387900 // 2^62 - 4
	twoTo62    int64 = 4611686018427387904 // 2^62, exactly representable
)

// TestCompareValues_LargeIntegerPremiseHolds is the precondition for every
// exactness claim below: the two TCK values really do collapse onto the same
// float64, so a promoting comparison really would conflate them. Without this,
// the exactness assertions would pass for a promoting implementation too.
func TestCompareValues_LargeIntegerPremiseHolds(t *testing.T) {
	t.Parallel()
	if float64(tckBigIntA) != float64(twoTo62) || float64(tckBigIntB) != float64(twoTo62) {
		t.Fatalf("premise broken: float64(%d)=%v float64(%d)=%v float64(%d)=%v — the three values no "+
			"longer share a float64 key, so the exactness tests below no longer discriminate",
			tckBigIntA, float64(tckBigIntA), tckBigIntB, float64(tckBigIntB), twoTo62, float64(twoTo62))
	}
	if tckBigIntA == twoTo62 || tckBigIntB == twoTo62 {
		t.Fatal("premise broken: the TCK values must be DISTINCT integers from 2^62")
	}
}

func TestCompareValues_UnifiedNumericOrderIsExact(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		a, b   lpg.PropertyValue
		want   int
		wantOK bool
	}{
		// One numeric order across the two kinds (CIP2016-06-14; TCK
		// Comparison1.feature "1 = 1.0", Comparison2.feature "1 < 1.0").
		{"int==float", lpg.Int64Value(1), lpg.Float64Value(1.0), 0, true},
		{"float==int", lpg.Float64Value(1.0), lpg.Int64Value(1), 0, true},
		{"int<float", lpg.Int64Value(1), lpg.Float64Value(1.5), -1, true},
		{"float<int", lpg.Float64Value(0.5), lpg.Int64Value(1), -1, true},
		{"int>float", lpg.Int64Value(2), lpg.Float64Value(1.5), 1, true},
		{"float>int", lpg.Float64Value(2.5), lpg.Int64Value(2), 1, true},
		{"int==int", lpg.Int64Value(7), lpg.Int64Value(7), 0, true},
		{"float==float", lpg.Float64Value(7.25), lpg.Float64Value(7.25), 0, true},

		// EXACT above 2^53: the two TCK values must not be folded onto 2^62.
		{"bigA>2^62", lpg.Int64Value(tckBigIntA), lpg.Float64Value(float64(twoTo62)), 1, true},
		{"bigB<2^62", lpg.Int64Value(tckBigIntB), lpg.Float64Value(float64(twoTo62)), -1, true},
		{"2^62==2^62", lpg.Int64Value(twoTo62), lpg.Float64Value(float64(twoTo62)), 0, true},
		{"2^62<bigA", lpg.Float64Value(float64(twoTo62)), lpg.Int64Value(tckBigIntA), -1, true},
		{"2^62>bigB", lpg.Float64Value(float64(twoTo62)), lpg.Int64Value(tckBigIntB), 1, true},

		// int64 extremes against the float64 range guards.
		{"maxint<2^63", lpg.Int64Value(math.MaxInt64), lpg.Float64Value(float64TwoTo63), -1, true},
		{"minint==-2^63", lpg.Int64Value(math.MinInt64), lpg.Float64Value(-float64TwoTo63), 0, true},
		{"maxint<+Inf", lpg.Int64Value(math.MaxInt64), lpg.Float64Value(math.Inf(1)), -1, true},
		{"minint>-Inf", lpg.Int64Value(math.MinInt64), lpg.Float64Value(math.Inf(-1)), 1, true},

		// Fractional parts on both sides of zero.
		{"int0<0.5", lpg.Int64Value(0), lpg.Float64Value(0.5), -1, true},
		{"int0>-0.5", lpg.Int64Value(0), lpg.Float64Value(-0.5), 1, true},
		{"int-1<-0.5", lpg.Int64Value(-1), lpg.Float64Value(-0.5), -1, true},

		// NaN: not a position in the order, so every relation over it is false.
		{"int vs NaN", lpg.Int64Value(1), lpg.Float64Value(math.NaN()), 0, false},
		{"NaN vs int", lpg.Float64Value(math.NaN()), lpg.Int64Value(1), 0, false},
		{"NaN vs float", lpg.Float64Value(math.NaN()), lpg.Float64Value(1.0), 0, false},
		{"NaN vs NaN", lpg.Float64Value(math.NaN()), lpg.Float64Value(math.NaN()), 0, false},

		// Strings order among themselves and never against a number.
		{"str<str", lpg.StringValue("a"), lpg.StringValue("b"), -1, true},
		{"str vs int", lpg.StringValue("1"), lpg.Int64Value(1), 0, false},
		{"int vs str", lpg.Int64Value(1), lpg.StringValue("1"), 0, false},

		// The kinds openCypher does not order at all.
		{"bool vs bool", lpg.BoolValue(true), lpg.BoolValue(false), 0, false},
		{"bytes vs bytes", lpg.BytesValue([]byte{1}), lpg.BytesValue([]byte{2}), 0, false},
		{"list vs list", lpg.ListValue(nil), lpg.ListValue(nil), 0, false},
		{"int vs bool", lpg.Int64Value(1), lpg.BoolValue(true), 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := compareValues(tc.a, tc.b)
			if ok != tc.wantOK {
				t.Fatalf("compareValues ok=%v, want %v (result %d)", ok, tc.wantOK, got)
			}
			if ok && got != tc.want {
				t.Fatalf("compareValues = %d, want %d", got, tc.want)
			}
		})
	}
}
