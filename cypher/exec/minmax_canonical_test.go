package exec

// minmax_canonical_test.go — pins the canonical min/max tie representative
// (rmp #2124) across the three implementations: the serial funcs.MinAgg/MaxAgg,
// the columnar minMaxKernel, and the parallel reducer accumulator.

import (
	"math"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
)

// canonicalTiePair is two distinct representations that expr.Compare orders
// equal, and the one min and max must both keep.
type canonicalTiePair struct {
	name      string
	a, b      expr.Value
	canonical expr.Value
}

func canonicalTiePairs(t *testing.T) []canonicalTiePair {
	t.Helper()
	big := int64(1) << 53
	negZero := expr.FloatValue(math.Copysign(0, -1))
	nan1 := expr.FloatValue(math.Float64frombits(0x7FF8000000000001))
	nan2 := expr.FloatValue(math.Float64frombits(0x7FF8000000000002))
	lisbon, err := time.LoadLocation("Europe/Lisbon")
	if err != nil {
		t.Fatalf("load zone: %v", err)
	}
	instant := time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC) // Lisbon is UTC+0 in January
	dtUTC := expr.DateTimeValue{T: instant}
	dtLisbon := expr.DateTimeValue{T: instant.In(lisbon)}
	dtPlus1 := expr.DateTimeValue{T: instant.In(time.FixedZone("", 3600))}

	return []canonicalTiePair{
		{"int-float-2^53", expr.IntegerValue(big), expr.FloatValue(float64(big)), expr.IntegerValue(big)},
		{"int-float-1", expr.FloatValue(1), expr.IntegerValue(1), expr.IntegerValue(1)},
		{"int-negzero", negZero, expr.IntegerValue(0), expr.IntegerValue(0)},
		{"signed-zero", negZero, expr.FloatValue(0), expr.FloatValue(0)},
		{"nan-payload", nan2, nan1, nan1},
		{"datetime-zone-name", dtUTC, dtLisbon, dtLisbon}, // offset equal; "Europe/Lisbon" < "UTC"
		{"datetime-offset", dtPlus1, dtUTC, dtUTC},        // offset 0 < 3600
		{"time-offset", expr.NewTime(13, 0, 0, 0, 3600), expr.NewTime(12, 0, 0, 0, 0), expr.NewTime(12, 0, 0, 0, 0)},
		{"list", expr.ListValue{expr.FloatValue(1), expr.IntegerValue(2)}, expr.ListValue{expr.IntegerValue(1), expr.FloatValue(2)},
			expr.ListValue{expr.IntegerValue(1), expr.FloatValue(2)}},
		{"nested-list", expr.ListValue{expr.ListValue{expr.FloatValue(3)}}, expr.ListValue{expr.ListValue{expr.IntegerValue(3)}},
			expr.ListValue{expr.ListValue{expr.IntegerValue(3)}}},
	}
}

// identicalRepr reports whether two values are the same representation: the
// same Go type and contents, with floats compared by bit pattern (NaN payloads
// render alike) and lists element by element (a list renders 1.0 as "1").
func identicalRepr(a, b expr.Value) bool {
	if al, ok := a.(expr.ListValue); ok {
		bl, ok := b.(expr.ListValue)
		if !ok || len(al) != len(bl) {
			return false
		}
		for i := range al {
			if !identicalRepr(al[i], bl[i]) {
				return false
			}
		}
		return true
	}
	if _, ok := a.(expr.IntegerValue); ok {
		bi, ok := b.(expr.IntegerValue)
		return ok && a.(expr.IntegerValue) == bi
	}
	af, aok := a.(expr.FloatValue)
	bf, bok := b.(expr.FloatValue)
	if aok || bok {
		return aok && bok && math.Float64bits(float64(af)) == math.Float64bits(float64(bf))
	}
	if ad, ok := a.(expr.DateTimeValue); ok {
		bd, ok := b.(expr.DateTimeValue)
		return ok && ad.T.Equal(bd.T) && ad.T.Location().String() == bd.T.Location().String()
	}
	return a.String() == b.String()
}

// TestCanonicalBefore_StrictOrderAndSerialAgreement proves, for every tie pair:
// the pair really ties under Compare and is really distinguishable; the exec
// canonicalBefore is a strict order on it (exactly one member precedes); and the
// serial funcs.MinAgg / funcs.MaxAgg keep that same member in BOTH arrival
// orders. The last clause pins the exec copy of the rule to the funcs copy.
func TestCanonicalBefore_StrictOrderAndSerialAgreement(t *testing.T) {
	for _, tc := range canonicalTiePairs(t) {
		t.Run(tc.name, func(t *testing.T) {
			if expr.Compare(tc.a, tc.b) != 0 {
				t.Fatalf("precondition: %v and %v do not tie under Compare", tc.a, tc.b)
			}
			if identicalRepr(tc.a, tc.b) {
				t.Fatalf("precondition: %v and %v are the same representation", tc.a, tc.b)
			}
			ab, ba := canonicalBefore(tc.a, tc.b), canonicalBefore(tc.b, tc.a)
			if ab == ba {
				t.Fatalf("canonicalBefore is not a strict order on the pair: a<b=%v b<a=%v", ab, ba)
			}
			execPick := tc.b
			if ab {
				execPick = tc.a
			}
			if !identicalRepr(execPick, tc.canonical) {
				t.Fatalf("exec canonical pick = %v, want %v", execPick, tc.canonical)
			}
			for _, f := range []struct {
				name string
				fac  funcs.AggregatorFactory
			}{{"min", funcs.NewMinAgg()}, {"max", funcs.NewMaxAgg()}} {
				for _, order := range [][2]expr.Value{{tc.a, tc.b}, {tc.b, tc.a}} {
					agg := f.fac()
					for _, v := range order {
						if err := agg.Step(v); err != nil {
							t.Fatal(err)
						}
					}
					if got := agg.Result(); !identicalRepr(got, tc.canonical) {
						t.Fatalf("serial %s over %v = %v, want canonical %v", f.name, order, got, tc.canonical)
					}
				}
			}
		})
	}
}

// TestCanonicalMapBefore_StrictOrder proves the map tie-break is a strict order
// on representations. expr.Compare orders maps by hash, so a genuine map tie
// needs a hash collision that no fixed fixture can promise; the tie-break is
// therefore exercised directly. Cases: same keys with an int/float value pair,
// and different key sets.
func TestCanonicalMapBefore_StrictOrder(t *testing.T) {
	cases := []struct {
		name        string
		first, last expr.MapValue
	}{
		{"int-before-float-value", expr.MapValue{"k": expr.IntegerValue(1)}, expr.MapValue{"k": expr.FloatValue(1)}},
		{"key-set", expr.MapValue{"a": expr.IntegerValue(9)}, expr.MapValue{"b": expr.IntegerValue(1)}},
		{"key-prefix", expr.MapValue{"a": expr.IntegerValue(1)}, expr.MapValue{"a": expr.IntegerValue(1), "b": expr.IntegerValue(1)}},
		{"value-order", expr.MapValue{"a": expr.IntegerValue(1)}, expr.MapValue{"a": expr.IntegerValue(2)}},
	}
	for _, tc := range cases {
		if !canonicalBefore(tc.first, tc.last) || canonicalBefore(tc.last, tc.first) {
			t.Fatalf("%s: want %v strictly before %v", tc.name, tc.first, tc.last)
		}
	}
	same := expr.MapValue{"a": expr.IntegerValue(1)}
	if canonicalBefore(same, expr.MapValue{"a": expr.IntegerValue(1)}) {
		t.Fatal("identical maps: canonicalBefore must report false")
	}
}

// TestMinMaxKernel_CanonicalTie proves the columnar kernel keeps the canonical
// representative in both arrival orders and through every typed step path
// (int, float, boxed), for min and max.
func TestMinMaxKernel_CanonicalTie(t *testing.T) {
	step := func(k *minMaxKernel, v expr.Value) {
		switch x := v.(type) {
		case expr.IntegerValue:
			k.stepInt(0, int64(x))
		case expr.FloatValue:
			k.stepFloat(0, float64(x))
		default:
			k.stepBoxed(0, v)
		}
	}
	for _, tc := range canonicalTiePairs(t) {
		for _, isMax := range []bool{false, true} {
			for _, order := range [][2]expr.Value{{tc.a, tc.b}, {tc.b, tc.a}} {
				k := &minMaxKernel{isMax: isMax}
				k.grow(1)
				step(k, order[0])
				step(k, order[1])
				if got := k.result(0); !identicalRepr(got, tc.canonical) {
					t.Fatalf("%s isMax=%v over %v = %v, want canonical %v", tc.name, isMax, order, got, tc.canonical)
				}
			}
		}
	}
}

// TestReducerAcc_CanonicalTie proves the parallel accumulator keeps the canonical
// representative whichever scan index the tied members carry, through its step
// and its combine, for min and max.
func TestReducerAcc_CanonicalTie(t *testing.T) {
	for _, tc := range canonicalTiePairs(t) {
		for _, isMax := range []bool{false, true} {
			kind := ReduceMin
			if isMax {
				kind = ReduceMax
			}
			for _, order := range [][2]expr.Value{{tc.a, tc.b}, {tc.b, tc.a}} {
				var acc reducerAcc
				acc.stepValue(order[0], 0, isMax)
				acc.stepValue(order[1], 1, isMax)
				if got := resultValue(acc, kind); !identicalRepr(got, tc.canonical) {
					t.Fatalf("%s step isMax=%v over %v = %v, want canonical %v", tc.name, isMax, order, got, tc.canonical)
				}

				var left, right reducerAcc
				left.stepValue(order[0], 0, isMax)
				right.stepValue(order[1], 1, isMax)
				combineAcc(&left, right, kind)
				if got := resultValue(left, kind); !identicalRepr(got, tc.canonical) {
					t.Fatalf("%s combine isMax=%v over %v = %v, want canonical %v", tc.name, isMax, order, got, tc.canonical)
				}
			}
		}
	}
}
