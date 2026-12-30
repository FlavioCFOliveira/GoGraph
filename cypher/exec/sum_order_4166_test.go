package exec_test

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/exactsum"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// permutations4166 calls f with every order of vals.
func permutations4166(vals []expr.Value, f func([]expr.Value)) {
	var walk func(int)
	walk = func(k int) {
		if k == len(vals) {
			f(vals)
			return
		}
		for i := k; i < len(vals); i++ {
			vals[k], vals[i] = vals[i], vals[k]
			walk(k + 1)
			vals[k], vals[i] = vals[i], vals[k]
		}
	}
	walk(0)
}

// TestSumOrder_4166 feeds the operator the same values in every order, by rows and by
// columns, with the engine's sum. Every order gives one outcome, and a group that overflows
// fails the operator before it emits a row, whichever group it is.
func TestSumOrder_4166(t *testing.T) {
	testfw.Begin(t)
	const maxI, minI = math.MaxInt64, math.MinInt64
	const overflow = "ArithmeticOverflow: sum() result exceeds Int64 range"
	const overDuration = "ArithmeticOverflow: sum() of durations is out of range"
	dv := func(days, seconds int64, nanos int32) expr.Value { return expr.NewDuration(0, days, seconds, nanos) }
	for _, tc := range []struct {
		vals []expr.Value
		want string
	}{
		{[]expr.Value{iv(maxI), iv(905), iv(-2000)}, "INTEGER 9223372036854774712"},
		{[]expr.Value{iv(maxI), iv(maxI), iv(minI), iv(minI), nv()}, "INTEGER -2"},
		{[]expr.Value{iv(maxI), iv(1)}, overflow},
		{[]expr.Value{iv(minI), iv(-1), iv(5), iv(-5)}, overflow},
		{[]expr.Value{iv(maxI), iv(905), fv(0.5)}, "FLOAT 9.223372036854776e+18"},
		{[]expr.Value{iv(maxI), iv(maxI), fv(0), iv(maxI), nv()}, "FLOAT 2.7670116110564327e+19"},
		{[]expr.Value{iv(1), fv(0.5), iv(2)}, "FLOAT 3.5"},
		{[]expr.Value{nv(), nv()}, "INTEGER 0"},
		{[]expr.Value{dv(0, maxI, 0), dv(0, 1, 0), dv(0, -5, 0), nv()}, "DURATION " + dv(0, maxI-4, 0).String()},
		{[]expr.Value{dv(1e14, 0, 0), dv(9e13, 0, 0), dv(-15e13, 0, 0)}, "DURATION P40000000000000D"},
		{[]expr.Value{dv(0, maxI, 6e8), dv(0, 0, 6e8)}, overDuration},
		{[]expr.Value{dv(1e14, 0, 0), dv(9e13, 0, 0), nv()}, overDuration},
	} {
		permutations4166(tc.vals, func(vals []expr.Value) {
			for _, useChunk := range []bool{false, true} {
				for _, last := range []bool{false, true} {
					// Group 0 holds a one, group 1 the values, first or last.
					rows := [][]expr.Value{{iv(0), iv(1)}}
					for _, v := range vals {
						rows = append(rows, []expr.Value{iv(1), v})
					}
					at := 1
					if !last {
						rows, at = append(rows[1:], rows[0]), 0
					}
					out, err := runAgg(t, rows, 2, []int{0}, []funcs.AggregatorFactory{exactsum.New}, useChunk)
					got := ""
					if ee := (*expr.EvalError)(nil); errors.As(err, &ee) {
						got = ee.Msg
						if len(out) != 0 {
							t.Errorf("%v: %d rows before the error", vals, len(out))
						}
					} else if err != nil || len(out) != 2 {
						t.Fatalf("%v: %d groups, error %v", vals, len(out), err)
					} else {
						got = fmt.Sprintf("%v %v", out[at][1].Kind(), out[at][1])
					}
					if !strings.EqualFold(got, tc.want) {
						t.Errorf("sum of %v (columns %v, last %v): %s, want %s", vals, useChunk, last, got, tc.want)
					}
				}
			}
		})
	}
}

// TestSumAggUnchanged_4166: a caller that gives the operator the public funcs.SumAgg keeps
// its rule, by rows and by columns: it fails at the step at which the running total leaves
// Int64, and passes in the order in which no step does.
func TestSumAggUnchanged_4166(t *testing.T) {
	testfw.Begin(t)
	for _, useChunk := range []bool{false, true} {
		run := func(vals ...expr.Value) ([]exec.Row, error) {
			rows := make([][]expr.Value, len(vals))
			for i, v := range vals {
				rows[i] = []expr.Value{v}
			}
			return runAgg(t, rows, 1, nil, []funcs.AggregatorFactory{funcs.NewSumAgg()}, useChunk)
		}
		const want = "ArithmeticOverflow: sum() result exceeds Int64 range (positive overflow at 9223372036854775807 + 905)"
		var ee *expr.EvalError
		if _, err := run(iv(math.MaxInt64), iv(905), iv(-2000)); !errors.As(err, &ee) || ee.Msg != want {
			t.Errorf("columns %v: error %v, want %s", useChunk, err, want)
		}
		out, err := run(iv(math.MaxInt64), iv(-2000), iv(905))
		if err != nil || len(out) != 1 || out[0][0] != iv(math.MaxInt64-2000+905) {
			t.Errorf("columns %v: %v, error %v", useChunk, out, err)
		}
	}
}
