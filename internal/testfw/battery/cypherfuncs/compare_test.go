package cypherfuncs_test

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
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
// CIP2016-06-14) and that HashRowEquivalent is equal for equivalent rows
// (grouping and DISTINCT would otherwise split equal rows).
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

// TestHashRowEqualityContract checks the documented contract of the two row
// hashes (rmp #3787): HashRow is equal for rows whose elements are pairwise of the
// same type and value, and does not follow equality (1 and 1.0 hash apart);
// HashRowEquivalent is equal for rows whose elements are pairwise equal.
func TestHashRowEqualityContract(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	vals := make([]expr.Value, 0, 69)
	vals = append(vals, expr.IntegerValue(1), expr.FloatValue(1), expr.FloatValue(0), expr.FloatValue(math.Copysign(0, -1)), expr.StringValue("a"))
	for range 64 {
		vals = append(vals, genValue(r, 2))
	}
	for _, a := range vals {
		for _, b := range vals {
			ra, rb := []expr.Value{a, expr.IntegerValue(7)}, []expr.Value{b, expr.IntegerValue(7)}
			if render(a) == render(b) && expr.HashRow(ra) != expr.HashRow(rb) {
				t.Fatalf("HashRow differs for the same row [%s] and [%s]", render(a), render(b))
			}
			if expr.IsTruthy(a.Equal(b)) && expr.HashRowEquivalent(ra) != expr.HashRowEquivalent(rb) {
				t.Fatalf("HashRowEquivalent differs for equal rows [%s] and [%s]", render(a), render(b))
			}
		}
	}
	if expr.HashRow([]expr.Value{expr.IntegerValue(1)}) == expr.HashRow([]expr.Value{expr.FloatValue(1)}) {
		t.Error("HashRow([1]) = HashRow([1.0]): its godoc says they hash apart")
	}
}

// TestEntityIntegerEquivalence requires a node or relationship never to be
// equivalent to a number (CIP2016-06-14: equivalence is equality except for
// null and NaN; values of different types are not equal): DISTINCT and
// grouping otherwise fold a node with the integer equal to its id. The same holds
// for `=`, IN and a simple CASE (rmp #3783).
func TestEntityIntegerEquivalence(t *testing.T) {
	testfw.Begin(t)
	for _, pair := range [][2]expr.Value{
		{expr.NodeValue{ID: 1}, expr.IntegerValue(1)},
		{expr.RelationshipValue{ID: 2, Type: "T"}, expr.IntegerValue(2)},
		{expr.NodeValue{ID: 3}, expr.FloatValue(3)},
	} {
		if expr.Equivalent(pair[0], pair[1]) {
			t.Errorf("Equivalent(%s, %s) = true, want false", render(pair[0]), render(pair[1]))
		}
		for _, p := range [][2]expr.Value{pair, {pair[1], pair[0]}} {
			if got := p[0].Equal(p[1]); got != expr.BoolValue(false) {
				t.Errorf("%s = %s is %v, want false", render(p[0]), render(p[1]), got)
			}
		}
	}

	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	run := func(q string) []expr.Value {
		t.Helper()
		res, err := eng.RunInTxAny(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var first []expr.Value
		for res.Next() {
			if first == nil {
				for i := range res.Columns() {
					first = append(first, res.ValueAt(i))
				}
			}
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return first
	}
	run("CREATE (:City)-[:R]->(:Town)")
	for _, e := range []string{"MATCH (e:City)", "MATCH ()-[e:R]->()"} {
		for _, c := range []struct {
			ret  string
			want expr.Value
		}{
			{"RETURN e = id(e)", expr.BoolValue(false)},
			{"RETURN id(e) = e", expr.BoolValue(false)},
			{"RETURN e <> id(e)", expr.BoolValue(true)},
			{"RETURN e = e", expr.BoolValue(true)},
			{"RETURN e IN [id(e)]", expr.BoolValue(false)},
			{"RETURN id(e) IN [e]", expr.BoolValue(false)},
			{"RETURN [e] = [id(e)]", expr.BoolValue(false)},
			{"RETURN CASE e WHEN id(e) THEN 1 ELSE 2 END", expr.IntegerValue(2)},
			{"UNWIND [e, id(e)] AS x RETURN count(DISTINCT x)", expr.IntegerValue(2)},
			{"UNWIND [e, id(e), e] AS x RETURN size(collect(DISTINCT x))", expr.IntegerValue(2)},
			{"UNWIND [e, id(e), e] AS x WITH DISTINCT x RETURN count(*)", expr.IntegerValue(2)},
			{"UNWIND [e, id(e), e] AS x WITH x, count(*) AS n RETURN count(n)", expr.IntegerValue(2)},
			{"WITH e AS a, id(e) AS b WHERE a = b RETURN count(*)", expr.IntegerValue(0)},
		} {
			q := e + " " + c.ret
			if got := run(q); len(got) != 1 || got[0] != c.want {
				t.Errorf("%s = %v, want %v", q, got, c.want)
			}
		}
	}
	// One node reaching a DISTINCT through two columns, one carried as the
	// pipeline's id and one as a node value, is one value.
	const mixed = "MATCH (l:City) CALL { MATCH (u:City) RETURN u } UNWIND [1, 2] AS i " +
		"WITH CASE WHEN i = 1 THEN l ELSE u END AS d WITH DISTINCT d RETURN count(*)"
	if got := run(mixed); len(got) != 1 || got[0] != expr.IntegerValue(1) {
		t.Errorf("%s = %v, want 1", mixed, got)
	}
}

// TestMapCompareEquivalence requires equivalent maps to compare equal
// (CIP2016-06-14: equivalence and orderability are aligned), whatever the
// representation of their numbers, and maps that differ in one entry to compare
// apart, with opposite signs from the two sides (rmp #3787).
func TestMapCompareEquivalence(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	check := func(a, b expr.MapValue, equivalent bool) {
		t.Helper()
		if got := expr.Equivalent(a, b); got != equivalent {
			t.Fatalf("Equivalent(%s, %s) = %v, want %v", render(a), render(b), got, equivalent)
		}
		ab, ba := expr.Compare(a, b), expr.Compare(b, a)
		if (ab == 0) != equivalent || ab != -ba {
			t.Fatalf("Compare(%s, %s) = %d, reverse %d; equivalent %v", render(a), render(b), ab, ba, equivalent)
		}
	}
	check(expr.MapValue{"a": expr.IntegerValue(2)}, expr.MapValue{"a": expr.FloatValue(2)}, true)
	check(expr.MapValue{"a": expr.Null}, expr.MapValue{"a": expr.Null}, true)
	check(expr.MapValue{"a": expr.Null}, expr.MapValue{"b": expr.Null}, false)
	for range testfw.AtLeast(r, 200) {
		a, b := expr.MapValue{}, expr.MapValue{}
		for range 1 + r.IntN(5) {
			k := genString(r)
			if r.IntN(2) == 0 {
				i := r.IntN(200) - 100
				a[k], b[k] = expr.IntegerValue(i), expr.FloatValue(i)
			} else {
				a[k] = genValue(r, 1)
				b[k] = a[k]
			}
		}
		check(a, b, true)
		k := testfw.Pick(r, slices.Sorted(maps.Keys(b)))
		delete(b, k)
		check(a, b, false)
		b[k+"'"] = a[k]
		if _, clash := a[k+"'"]; !clash {
			check(a, b, false)
		}
	}
}
