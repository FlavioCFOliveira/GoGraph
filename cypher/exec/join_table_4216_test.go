package exec

// join_table_4216_test.go — the table of the hash joins gives the rows with a key in the order of the build
// (rmp #4216).
//
// Layer: short.

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestJoinTable_AgreesWithScan compares the table with a scan over the keys, for integers alone and for keys of every
// kind: equal numbers of two kinds, integers that share a float, one key for many rows, and none.
func TestJoinTable_AgreesWithScan(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ints := func() expr.Value {
		switch r.IntN(4) {
		case 0:
			return expr.IntegerValue(1<<53 + r.IntN(3))
		case 1:
			return expr.IntegerValue(-r.IntN(1000))
		default:
			return expr.IntegerValue(r.IntN(50))
		}
	}
	others := []expr.Value{
		expr.FloatValue(3), expr.FloatValue(3.5), expr.FloatValue(1 << 53), expr.FloatValue(0), expr.FloatValue(math.Copysign(0, -1)),
		expr.FloatValue(math.Inf(1)), expr.StringValue("3"), expr.StringValue(""), expr.StringValue(strings.Repeat("a", 300)), expr.BoolValue(true),
		expr.NewDate(2020, 1, 1), expr.ListValue{expr.IntegerValue(1)}, expr.ListValue{expr.FloatValue(1)}, expr.ListValue{expr.Null},
		expr.MapValue{"a": expr.IntegerValue(1)}, expr.NodeValue{ID: 3},
	}
	anyKey := func() expr.Value {
		if r.IntN(2) == 0 {
			return ints()
		}
		return others[r.IntN(len(others))]
	}
	found := 0
	for range testfw.AtLeast(r, 200) {
		var table joinTable
		size := []int{0, 1, 2, 3, 40, 500}[r.IntN(6)]
		table.start(r.IntN(2) * size)
		key, mixed := ints, r.IntN(2) == 0
		if mixed {
			key = anyKey
		}
		keys := make([]expr.Value, size)
		for i := range keys {
			keys[i] = key()
			if n, ok := keys[i].(expr.IntegerValue); ok && r.IntN(2) == 0 {
				table.addInt(int64(n))
			} else {
				table.add(keys[i])
			}
		}
		table.link()
		if table.len() != size || !mixed && table.vals != nil {
			t.Fatalf("%d rows for %d, values %v for integers", table.len(), size, table.vals != nil)
		}
		for range 60 {
			k := anyKey()
			var got, want []int
			for p := table.probe(k); ; {
				row, ok := table.next(&p)
				if !ok {
					break
				}
				got = append(got, row)
			}
			for i := range keys {
				if expr.IsTruthy(keys[i].Equal(k)) {
					want = append(want, i)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%v of %v: rows %v, want %v", k, keys, got, want)
			}
			found += len(want)
		}
		table.release()
	}
	if found == 0 {
		t.Error("no key was found: the comparison proves nothing")
	}
}

// TestHashJoin_BuildSide: the join gives the same rows whether it is told of its build side or not.
func TestHashJoin_BuildSide(t *testing.T) {
	testfw.Begin(t)
	const rows = 20000
	first := func(r Row) (expr.Value, error) { return r[0], nil }
	unboxed := func(r Row) (int64, expr.Value, error) {
		if i, ok := r[0].(expr.IntegerValue); ok {
			return int64(i), nil, nil
		}
		return 0, r[0], nil
	}
	probe := func() *sliceSource {
		return &sliceSource{rows: []Row{{expr.IntegerValue(1_000_007)}, {expr.FloatValue(1_009_000)}, {expr.Null}, {expr.IntegerValue(7)}, {expr.StringValue("1000007")}}}
	}
	results := make([]string, 0, 2)
	for _, told := range []bool{false, true} {
		join := NewHashJoin(&genSource{n: rows}, probe(), first, first, false)
		if told {
			join.WithBuildSide(rows, unboxed)
		}
		if err := join.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		var row Row
		for {
			ok, err := join.Next(&row)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			fmt.Fprintln(&out, row)
		}
		if err := join.Close(); err != nil {
			t.Fatal(err)
		}
		results = append(results, out.String())
	}
	if results[0] != results[1] || strings.Count(results[0], "\n") != 2 {
		t.Errorf("rows %q, and %q when told of the build side, want two", results[0], results[1])
	}
}
