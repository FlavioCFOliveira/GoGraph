package cypherfuncs_test

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func isNaNValue(v expr.Value) bool {
	f, ok := v.(expr.FloatValue)
	return ok && math.IsNaN(float64(f))
}

// TestCompareTotalOrder checks that expr.Compare is a total order on random
// values of every kind: reflexive, antisymmetric and transitive, null after
// every value, NaN after every other number (CIP2016-06-14 orderability).
func TestCompareTotalOrder(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := testfw.AtLeast(r, 3000)
	vals := make([]expr.Value, 0, 64)
	for range 64 {
		vals = append(vals, genValue(r, 2))
	}
	vals = append(vals, expr.Null, expr.FloatValue(math.NaN()), expr.FloatValue(math.Inf(1)), expr.IntegerValue(math.MaxInt64))
	for range n {
		a, b, c := vals[r.IntN(len(vals))], vals[r.IntN(len(vals))], vals[r.IntN(len(vals))]
		if expr.Compare(a, a) != 0 {
			t.Fatalf("Compare(%s, itself) = %d", render(a), expr.Compare(a, a))
		}
		ab, ba := expr.Compare(a, b), expr.Compare(b, a)
		if ab != -ba {
			t.Fatalf("antisymmetry: Compare(%s, %s) = %d, reverse %d", render(a), render(b), ab, ba)
		}
		if ab <= 0 && expr.Compare(b, c) <= 0 && expr.Compare(a, c) > 0 {
			t.Fatalf("transitivity: %s <= %s <= %s but Compare(a, c) = %d", render(a), render(b), render(c), expr.Compare(a, c))
		}
		if expr.IsNull(b) && !expr.IsNull(a) && ab >= 0 {
			t.Fatalf("null is not after %s: Compare = %d", render(a), ab)
		}
		if isNaNValue(b) && !isNaNValue(a) && (a.Kind() == expr.IntegerValue(0).Kind() || a.Kind() == expr.FloatValue(0).Kind()) && ab >= 0 {
			t.Fatalf("NaN is not after the number %s: Compare = %d", render(a), ab)
		}
	}
}

// TestEquivalenceContracts checks that expr.Equivalent agrees with
// expr.Compare (equivalent values have the same position under orderability,
// CIP2016-06-14) and that the hashes keep their documented contracts:
// HashRowEquivalent is equal for equivalent rows (grouping and DISTINCT would
// otherwise split equal rows), HashRow is equal for rows whose elements are
// pairwise equal.
func TestEquivalenceContracts(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := testfw.AtLeast(r, 3000)
	vals := make([]expr.Value, 0, 96)
	for range 64 {
		vals = append(vals, genValue(r, 2))
	}
	// Equivalent pairs of different representations.
	vals = append(vals,
		expr.IntegerValue(1), expr.FloatValue(1), expr.FloatValue(0), expr.FloatValue(math.Copysign(0, -1)),
		expr.FloatValue(math.NaN()), expr.FloatValue(math.Float64frombits(0x7ff8000000000001)),
		expr.ListValue{expr.IntegerValue(1), expr.Null}, expr.ListValue{expr.FloatValue(1), expr.Null},
		expr.MapValue{"a": expr.IntegerValue(2)}, expr.MapValue{"a": expr.FloatValue(2)},
		expr.Null)
	for range n {
		a, b := vals[r.IntN(len(vals))], vals[r.IntN(len(vals))]
		if entityNumber(a, b) {
			continue // rmp #3783, TestEntityIntegerEquivalence
		}
		_, am := a.(expr.MapValue)
		_, bm := b.(expr.MapValue)
		if am && bm {
			continue // rmp #3787, TestMapCompareEquivalence
		}
		eq := expr.Equivalent(a, b)
		if eq != expr.Equivalent(b, a) {
			t.Fatalf("Equivalent is not symmetric on %s, %s", render(a), render(b))
		}
		if eq != (expr.Compare(a, b) == 0) {
			t.Fatalf("Equivalent(%s, %s) = %v but Compare = %d", render(a), render(b), eq, expr.Compare(a, b))
		}
		ra, rb := []expr.Value{a, expr.IntegerValue(7)}, []expr.Value{b, expr.IntegerValue(7)}
		if eq && expr.HashRowEquivalent(ra) != expr.HashRowEquivalent(rb) {
			t.Fatalf("HashRowEquivalent differs for equivalent rows [%s] and [%s]", render(a), render(b))
		}
	}
}

// TestHashRowEqualityContract checks expr.HashRow's documented contract:
// rows whose elements are pairwise equal hash equally. It fails for 1 and 1.0
// (rmp #3787) and runs under AwaitsFix until fixed.
func TestHashRowEqualityContract(t *testing.T) {
	env := testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3787")
	r := env.Rand()
	vals := make([]expr.Value, 0, 69)
	vals = append(vals, expr.IntegerValue(1), expr.FloatValue(1), expr.FloatValue(0), expr.FloatValue(math.Copysign(0, -1)), expr.StringValue("a"))
	for range 64 {
		vals = append(vals, genValue(r, 2))
	}
	for _, a := range vals {
		for _, b := range vals {
			ra, rb := []expr.Value{a, expr.IntegerValue(7)}, []expr.Value{b, expr.IntegerValue(7)}
			if expr.IsTruthy(a.Equal(b)) && expr.HashRow(ra) != expr.HashRow(rb) {
				t.Fatalf("HashRow differs for equal rows [%s] and [%s]", render(a), render(b))
			}
		}
	}
}

// entityNumber reports a node or relationship paired with a number, on
// which Equivalent departs from the CIP (rmp #3783).
func entityNumber(a, b expr.Value) bool {
	isEntity := func(v expr.Value) bool {
		switch v.(type) {
		case expr.NodeValue, expr.RelationshipValue:
			return true
		}
		return false
	}
	isNumber := func(v expr.Value) bool {
		switch v.(type) {
		case expr.IntegerValue, expr.FloatValue:
			return true
		}
		return false
	}
	return (isEntity(a) && isNumber(b)) || (isNumber(a) && isEntity(b))
}

// TestEntityIntegerEquivalence requires a node or relationship never to be
// equivalent to a number (CIP2016-06-14: equivalence is equality except for
// null and NaN; values of different types are not equal): DISTINCT and
// grouping otherwise fold a node with the integer equal to its id.
func TestEntityIntegerEquivalence(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3783")
	for _, pair := range [][2]expr.Value{
		{expr.NodeValue{ID: 1}, expr.IntegerValue(1)},
		{expr.RelationshipValue{ID: 2, Type: "T"}, expr.IntegerValue(2)},
		{expr.NodeValue{ID: 3}, expr.FloatValue(3)},
	} {
		if expr.Equivalent(pair[0], pair[1]) {
			t.Errorf("Equivalent(%s, %s) = true, want false", render(pair[0]), render(pair[1]))
		}
	}
}

// TestMapCompareEquivalence requires equivalent maps to compare equal
// (CIP2016-06-14: equivalence and orderability are aligned).
func TestMapCompareEquivalence(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3787")
	a, b := expr.MapValue{"a": expr.IntegerValue(2)}, expr.MapValue{"a": expr.FloatValue(2)}
	if expr.Equivalent(a, b) && expr.Compare(a, b) != 0 {
		t.Errorf("Equivalent(%s, %s) = true but Compare = %d", render(a), render(b), expr.Compare(a, b))
	}
}
