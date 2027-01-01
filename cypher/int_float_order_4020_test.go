package cypher_test

import (
	"fmt"
	"math"
	"math/big"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestIntegerFloatOrderIsExact_4020: an INTEGER and a FLOAT compare as the numbers they
// are, whatever the plan (rmp #4020). The integer was rounded to a float first, so above
// 2^53 a filter kept or dropped the wrong rows, and a range index gave others.
func TestIntegerFloatOrderIsExact_4020(t *testing.T) {
	testfw.Begin(t).Parallel()
	ints := []int64{
		0, 1, -1, 1 << 53, 1<<53 + 1, 1<<53 - 1, -(1 << 53), -(1 << 53) - 1, 1<<62 + 1,
		math.MaxInt64, math.MaxInt64 - 1, math.MinInt64, math.MinInt64 + 1,
	}
	floats := []float64{
		0, 0.5, -0.5, 1, 1 << 53, 1<<53 + 2, -(1 << 53), 1 << 62, 1 << 63, -(1 << 63),
		math.MaxFloat64, math.Inf(1), math.Inf(-1), math.Copysign(0, -1),
	}
	ops := map[string]func(c int) bool{
		"<":  func(c int) bool { return c < 0 },
		"<=": func(c int) bool { return c <= 0 },
		">":  func(c int) bool { return c > 0 },
		">=": func(c int) bool { return c >= 0 },
	}
	// The oracle: the order of the two as numbers of unlimited precision.
	order := func(i int64, f float64) int {
		return new(big.Float).SetInt64(i).Cmp(new(big.Float).SetFloat64(f))
	}

	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	run := func(q string, params map[string]expr.Value) string {
		t.Helper()
		res, err := eng.RunInTx(t.Context(), q, params)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		out := ""
		for res.Next() {
			out += fmt.Sprint(res.Record()["x"])
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: close: %v", q, err)
		}
		return out
	}

	for op, holds := range ops {
		for _, i := range ints {
			for _, f := range floats {
				params := map[string]expr.Value{"i": expr.IntegerValue(i), "f": expr.FloatValue(f)}
				c := order(i, f)
				for q, want := range map[string]bool{
					"RETURN $i " + op + " $f AS x":           holds(c),
					"RETURN $f " + op + " $i AS x":           holds(-c),
					"RETURN [1, $i] " + op + " [1, $f] AS x": holds(c),
				} {
					if got := run(q, params); got != fmt.Sprint(want) {
						t.Errorf("%s with i = %d, f = %v: %s, want %t", q, i, f, got, want)
					}
				}
			}
		}
	}

	// The same filters with a scan and with a seek of the range index.
	run("UNWIND range(1, 300) AS s CREATE (:X {p: 's' + s})", nil)
	for _, i := range ints {
		run("CREATE (:X {p: $i})", map[string]expr.Value{"i": expr.IntegerValue(i)})
	}
	check := func(plan string) {
		t.Helper()
		for op, holds := range ops {
			for _, f := range floats {
				want := 0
				for _, i := range ints {
					if holds(order(i, f)) {
						want++
					}
				}
				q := "MATCH (n:X) WHERE n.p " + op + " $f RETURN count(*) AS x"
				if got := run(q, map[string]expr.Value{"f": expr.FloatValue(f)}); got != fmt.Sprint(want) {
					t.Errorf("%s, n.p %s %v: %s rows, want %d", plan, op, f, got, want)
				}
			}
		}
	}
	check("without an index")
	run("CREATE INDEX x_p FOR (n:X) ON (n.p) OPTIONS {indexType: 'btree'}", nil)
	check("with a range index")
}
