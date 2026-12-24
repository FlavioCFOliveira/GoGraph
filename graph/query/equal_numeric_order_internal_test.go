package query

// equal_numeric_order_internal_test.go — white-box regression cover for the
// unified numeric EQUALITY (task #2601). The retired in-memory engine's
// index-arm proofs (spy hash and btree indexes) went with that engine (task
// 3532).
//
// Three things are proven here that cannot be observed from outside the package:
//
//  1. equalValue implements ONE numeric relation across INTEGER and FLOAT, and
//     implements it EXACTLY — the pair the openCypher TCK uses to forbid a
//     float64 promotion stays distinct.
//  2. equalValue is the EQUALITY relation, not equivalence: NaN is not equal to
//     itself. That is the one place the three candidate relations disagree, and
//     it is asserted rather than left to a comment.
//  3. equalValue and valueInRange(v, e, e) agree on every ORDERABLE kind, which
//     is the asymmetry #2601 closed, and DISAGREE on the equatable-but-not-
//     orderable kinds, which is correct and must stay.

import (
	"math"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
)

// ----- the relation itself --------------------------------------------------

// TestEqualValue_UnifiedNumericEqualityIsExact drives equalValue directly over
// the cross-kind and large-integer pairs. The large-integer premise is asserted
// by TestCompareValues_LargeIntegerPremiseHolds in the companion file, which is
// what makes the exactness rows below discriminate a promoting implementation.
func TestEqualValue_UnifiedNumericEqualityIsExact(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		a, b lpg.PropertyValue
		want bool
	}{
		// One numeric kind, both directions.
		{"int 5 == float 5", lpg.Int64Value(5), lpg.Float64Value(5), true},
		{"float 5 == int 5", lpg.Float64Value(5), lpg.Int64Value(5), true},
		{"int 5 != float 5.5", lpg.Int64Value(5), lpg.Float64Value(5.5), false},
		{"float 5.5 != int 5", lpg.Float64Value(5.5), lpg.Int64Value(5), false},
		{"int 5 == int 5", lpg.Int64Value(5), lpg.Int64Value(5), true},
		{"float 5.5 == float 5.5", lpg.Float64Value(5.5), lpg.Float64Value(5.5), true},

		// The TCK's own forbidden promotion: all three share one float64.
		{"2^62+1 != 2^62-4", lpg.Int64Value(tckBigIntA), lpg.Int64Value(tckBigIntB), false},
		{"2^62+1 != float 2^62", lpg.Int64Value(tckBigIntA), lpg.Float64Value(float64(twoTo62)), false},
		{"2^62-4 != float 2^62", lpg.Int64Value(tckBigIntB), lpg.Float64Value(float64(twoTo62)), false},
		{"2^62 == float 2^62", lpg.Int64Value(twoTo62), lpg.Float64Value(float64(twoTo62)), true},

		// The int64 extremes, where float64(i) lands on the wrong side of i.
		{"MaxInt64 != float 2^63", lpg.Int64Value(math.MaxInt64),
			lpg.Float64Value(float64TwoTo63), false},
		{"MinInt64 == float -2^63", lpg.Int64Value(math.MinInt64),
			lpg.Float64Value(-float64TwoTo63), true},

		// Infinities are ordered but equal to no integer.
		{"int 0 != +Inf", lpg.Int64Value(0), lpg.Float64Value(math.Inf(1)), false},
		{"int 0 != -Inf", lpg.Int64Value(0), lpg.Float64Value(math.Inf(-1)), false},
		{"+Inf == +Inf", lpg.Float64Value(math.Inf(1)), lpg.Float64Value(math.Inf(1)), true},

		// Signed zero: -0.0 == +0.0 == 0 under IEEE-754.
		{"int 0 == float -0.0", lpg.Int64Value(0), lpg.Float64Value(math.Copysign(0, -1)), true},
		{"float -0.0 == float 0.0", lpg.Float64Value(math.Copysign(0, -1)), lpg.Float64Value(0), true},

		// INTEGER x FLOAT is the ONLY off-diagonal pair openCypher unifies.
		{"int 5 != string \"5\"", lpg.Int64Value(5), lpg.StringValue("5"), false},
		{"string \"5\" != float 5", lpg.StringValue("5"), lpg.Float64Value(5), false},
		{"int 1 != bool true", lpg.Int64Value(1), lpg.BoolValue(true), false},
		{"bool true != int 1", lpg.BoolValue(true), lpg.Int64Value(1), false},

		// Within-kind equality for the kinds #2601 did not touch.
		{"string equal", lpg.StringValue("a"), lpg.StringValue("a"), true},
		{"string unequal", lpg.StringValue("a"), lpg.StringValue("b"), false},
		{"bool equal", lpg.BoolValue(true), lpg.BoolValue(true), true},
		{"bool unequal", lpg.BoolValue(true), lpg.BoolValue(false), false},
		{"bytes equal", lpg.BytesValue([]byte{1, 2}), lpg.BytesValue([]byte{1, 2}), true},
		{"bytes unequal length", lpg.BytesValue([]byte{1, 2}), lpg.BytesValue([]byte{1}), false},
		{"bytes unequal content", lpg.BytesValue([]byte{1, 2}), lpg.BytesValue([]byte{1, 3}), false},

		// Lists compare element by element (rmp #4026).
		{"equal lists", lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1)}),
			lpg.ListValue([]lpg.PropertyValue{lpg.Float64Value(1)}), true},
		{"lists that hold NaN", lpg.ListValue([]lpg.PropertyValue{lpg.Float64Value(math.NaN())}),
			lpg.ListValue([]lpg.PropertyValue{lpg.Float64Value(math.NaN())}), false},
		{"zero-kind values", lpg.PropertyValue{}, lpg.PropertyValue{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := propeq.Equal(tc.a, tc.b); got != tc.want {
				t.Fatalf("propeq.Equal(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			// Equality is SYMMETRIC. Asserting it here is what keeps the
			// cross-kind numeric arm from being written in one direction only.
			if got := propeq.Equal(tc.b, tc.a); got != tc.want {
				t.Fatalf("equalValue is not symmetric: (%v, %v) = %v but the reverse = %v",
					tc.a, tc.b, tc.want, got)
			}
		})
	}
}

// TestEqualValue_NaNIsNeverEqual pins the NaN decision explicitly, because it is
// the single point at which the three relations that all unify INTEGER and
// FLOAT disagree:
//
//	equality       NaN = NaN is FALSE   <- what equalValue implements
//	comparability  NaN is unordered     <- valueInRange, same observable outcome
//	equivalence    NaN = NaN is TRUE    <- a value set's canonical key
//	                                       (cypher/exec/constraints.go
//	                                       floatCanonicalKey), NOT reused here
//
// Getting this wrong by reusing the canonical-key path would be invisible to
// every other test in this package, so it is asserted on its own.
func TestEqualValue_NaNIsNeverEqual(t *testing.T) {
	t.Parallel()

	nan := lpg.Float64Value(math.NaN())
	others := []lpg.PropertyValue{
		nan,
		lpg.Float64Value(0),
		lpg.Float64Value(math.Inf(1)),
		lpg.Float64Value(math.Inf(-1)),
		lpg.Int64Value(0),
		lpg.Int64Value(math.MaxInt64),
		lpg.Int64Value(math.MinInt64),
	}
	for _, o := range others {
		if propeq.Equal(nan, o) {
			t.Errorf("propeq.Equal(NaN, %v) reported EQUAL; under openCypher equality every "+
				"comparison against NaN is false", o)
		}
		if propeq.Equal(o, nan) {
			t.Errorf("propeq.Equal(%v, NaN) reported EQUAL", o)
		}
	}
	// The one that matters most, stated separately so a failure names it.
	if propeq.Equal(nan, nan) {
		t.Fatal("propeq.Equal(NaN, NaN) reported EQUAL: that is the EQUIVALENCE relation " +
			"(a value set folds NaN onto itself), not the EQUALITY relation this predicate " +
			"implements")
	}
}

// TestEqualValue_AgreesWithDegenerateRangeOnOrderableKinds is the definitional
// form of the asymmetry #2601 closed: for an ORDERABLE value, equalValue and
// valueInRange(v, e, e) are the same predicate.
//
// The second half is as load-bearing as the first. openCypher's equatability is
// WIDER than its comparability, so for BOOLEAN, BYTES and TIME the two must
// DISAGREE — equalValue matches, valueInRange cannot, because compareValues
// reports every pair over those kinds as unordered. Pinning the disagreement is
// what stops a later reader from "finishing" #2601 by widening compareValues,
// which would make WithRange match over unordered kinds.
func TestEqualValue_AgreesWithDegenerateRangeOnOrderableKinds(t *testing.T) {
	t.Parallel()

	orderable := []lpg.PropertyValue{
		lpg.Int64Value(0), lpg.Int64Value(5), lpg.Int64Value(-7),
		lpg.Int64Value(math.MaxInt64), lpg.Int64Value(math.MinInt64),
		lpg.Int64Value(twoTo62), lpg.Int64Value(tckBigIntA), lpg.Int64Value(tckBigIntB),
		lpg.Float64Value(0), lpg.Float64Value(5), lpg.Float64Value(5.5),
		lpg.Float64Value(math.Copysign(0, -1)),
		lpg.Float64Value(math.Inf(1)), lpg.Float64Value(math.Inf(-1)),
		lpg.Float64Value(math.NaN()),
		lpg.StringValue(""), lpg.StringValue("a"),
	}
	agreedTrue := 0
	for _, v := range orderable {
		for _, e := range orderable {
			eq := propeq.Equal(v, e)
			rg := valueInRange(v, e, e)
			if eq != rg {
				t.Fatalf("propeq.Equal(%v, %v) = %v but valueInRange(%v, %v, %v) = %v: an equality "+
					"and the degenerate range over the same ORDERABLE value must agree (#2601)",
					v, e, eq, v, e, e, rg)
			}
			if eq {
				agreedTrue++
			}
		}
	}
	if agreedTrue == 0 {
		t.Fatal("every pair agreed on FALSE; two predicates that both reject everything agree " +
			"vacuously, so the identity would prove nothing")
	}

	// The complementary half: equatable but NOT orderable, so the two relations
	// must part company.
	notOrderable := []lpg.PropertyValue{
		lpg.BoolValue(true),
		lpg.BoolValue(false),
		lpg.BytesValue([]byte{1, 2, 3}),
		lpg.TimeValue(time.Date(2026, time.August, 21, 12, 0, 0, 0, time.UTC)),
	}
	for _, v := range notOrderable {
		if !propeq.Equal(v, v) {
			t.Errorf("propeq.Equal(%v, %v) = false: openCypher makes this kind EQUATABLE", v, v)
		}
		if valueInRange(v, v, v) {
			t.Errorf("valueInRange(%v, %v, %v) = true: openCypher does not ORDER this kind, so "+
				"both bound tests are unordered and no range over it can hold", v, v, v)
		}
	}
}
