package cypher

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// columnar4166 counts the aggregations that read columns.
type columnar4166 struct{ n atomic.Uint64 }

func (c *columnar4166) IncCounter(name string, delta uint64) {
	if name == "cypher.exec.columnar_agg.engage" {
		c.n.Add(delta)
	}
}
func (c *columnar4166) ObserveLatency(string, time.Duration) {}
func (c *columnar4166) SetGauge(string, float64)             {}

// outcome4166 returns the column s of the one row of q, with its type, or the error.
func outcome4166(t *testing.T, e *Engine, q string, params map[string]expr.Value) string {
	t.Helper()
	res, err := e.Run(t.Context(), q, params)
	if err == nil {
		defer func() { _ = res.Close() }()
		out := []string{}
		for res.Next() {
			v := res.Record()["s"]
			out = append(out, fmt.Sprintf("%T %v", v, v))
		}
		if err = res.Err(); err == nil {
			return strings.Join(out, "; ")
		}
		if len(out) != 0 {
			t.Errorf("%s: %q before the error", q, out)
		}
	}
	var ee *expr.EvalError
	if !errors.As(err, &ee) {
		t.Fatalf("%s: %v", q, err)
	}
	return ee.Msg
}

// orders4166 calls f with every order of vals.
func orders4166(vals []expr.Value, k int, f func([]expr.Value)) {
	if k == len(vals) {
		f(vals)
		return
	}
	for i := k; i < len(vals); i++ {
		vals[k], vals[i] = vals[i], vals[k]
		orders4166(vals, k+1, f)
		vals[k], vals[i] = vals[i], vals[k]
	}
}

func seconds4166(n int64) expr.Value { return expr.NewDuration(0, 0, n, 0) }
func days4166(n int64) expr.Value    { return expr.NewDuration(0, n, 0, 0) }

const (
	overDuration4166 = "ArithmeticOverflow: sum() of durations is out of range"

	overflow4166 = "ArithmeticOverflow: sum() result exceeds Int64 range"
	max4166      = expr.IntegerValue(math.MaxInt64)
	min4166      = expr.IntegerValue(math.MinInt64)
	quarter4166  = expr.IntegerValue(1 << 62)
)

// TestSumOrder_4166 sums the same values in every order over every way the engine adds: by
// rows and by columns, one group and several, under a filter, a LIMIT, a subquery and
// PROFILE, beside other aggregates, with parallel scans, and with a memory account. Each
// gives the outcome that the values alone define.
func TestSumOrder_4166(t *testing.T) {
	testfw.Begin(t)
	be := &columnar4166{}
	metrics.SetBackend(be)
	defer metrics.SetBackend(nil)
	engines := map[string]*Engine{
		"default":  NewEngine(lpgtest.StringFloat64(t)),
		"parallel": NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{ParallelScanThreshold: 1}),
		"account":  NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{MemoryBudget: 64 << 20, MaxStatementMemory: 32 << 20}),
	}
	label := 0
	for _, tc := range []struct {
		vals []expr.Value
		want string
	}{
		{[]expr.Value{max4166, expr.IntegerValue(905), expr.IntegerValue(-2000)}, "expr.IntegerValue 9223372036854774712"},
		{[]expr.Value{max4166, expr.IntegerValue(1)}, overflow4166},
		{[]expr.Value{min4166, expr.IntegerValue(-1), expr.Null}, overflow4166},
		{[]expr.Value{max4166, expr.IntegerValue(905), expr.FloatValue(0.5)}, "expr.FloatValue 9.223372036854776e+18"},
		{[]expr.Value{expr.IntegerValue(1), expr.FloatValue(0.5), expr.IntegerValue(2)}, "expr.FloatValue 3.5"},
		{[]expr.Value{expr.Null}, "expr.IntegerValue 0"},
		{nil, "expr.IntegerValue 0"},
		{[]expr.Value{seconds4166(math.MaxInt64), seconds4166(1), seconds4166(-5)}, "expr.DurationValue " + seconds4166(math.MaxInt64-4).String()},
		{[]expr.Value{days4166(1e14), days4166(9e13), days4166(-15e13), expr.Null}, "expr.DurationValue P40000000000000D"},
		{[]expr.Value{seconds4166(math.MaxInt64), seconds4166(1)}, overDuration4166},
		{[]expr.Value{days4166(1e14), days4166(9e13), expr.Null}, overDuration4166},
	} {
		orders4166(tc.vals, 0, func(vals []expr.Value) {
			label++
			params := map[string]expr.Value{"vs": expr.ListValue(append([]expr.Value{}, vals...))}
			l := fmt.Sprintf("L%d", label)
			for name, e := range engines {
				check := func(q string) {
					t.Helper()
					if got := outcome4166(t, e, q, params); got != tc.want {
						t.Errorf("%s: %s over %v: %s, want %s", name, q, vals, got, tc.want)
					}
				}
				for _, q := range []string{
					"UNWIND $vs AS x RETURN sum(x) AS s",
					"PROFILE UNWIND $vs AS x RETURN sum(x) AS s",
					"UNWIND $vs AS x WITH sum(x) AS s WHERE s <> 77 RETURN s",
					"UNWIND $vs AS x RETURN collect(x) AS l, sum(x) AS s, sum(DISTINCT x) AS d, max(x) AS m",
					"CALL { UNWIND $vs AS x RETURN sum(x) AS s } RETURN s",
					"UNWIND $vs AS x RETURN sum(x) AS s ORDER BY s LIMIT 1",
				} {
					check(q)
				}
				// One value at a time: a parallel scan need not keep the order of one CREATE.
				riMust(t, e, "CREATE (:Other {g: 0, p: 1})")
				for _, v := range vals {
					res, err := e.RunAny(t.Context(), "CREATE (:"+l+" {g: 1, p: $v})", map[string]any{"v": v})
					mustNoErr(t, err)
					mustNoErr(t, res.Err())
					mustNoErr(t, res.Close())
				}
				before := be.n.Load()
				check("MATCH (n:" + l + ") RETURN sum(n.p) AS s")
				if be.n.Load() == before && name == "default" {
					t.Fatal("no aggregation read columns")
				}
				if len(vals) > 0 {
					check("MATCH (n:" + l + ") RETURN n.g AS g, sum(n.p) AS s")
				}
			}
		})
	}
}

// TestSumGroups_4166: a group that overflows ends the statement whatever its place among
// the groups, also when a LIMIT would have dropped it.
func TestSumGroups_4166(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, rows := range []string{"[[1, 5], [2, $max], [2, 1]]", "[[2, $max], [1, 5], [2, 1]]", "[[2, $max], [2, 1], [1, 5]]"} {
		for _, tail := range []string{"", " LIMIT 1", " ORDER BY g LIMIT 1"} {
			q := "UNWIND " + rows + " AS r RETURN r[0] AS g, sum(r[1]) AS s" + tail
			if got := outcome4166(t, e, q, map[string]expr.Value{"max": max4166}); got != overflow4166 {
				t.Errorf("%s: %s, want %s", q, got, overflow4166)
			}
		}
	}
}

// TestSumDistinct_4166: among equal numbers of both types the sum of the distinct ones is a
// Float, also when the Float is the one that DISTINCT drops. The other aggregates, RETURN
// DISTINCT and the grouping keys keep the first one.
func TestSumDistinct_4166(t *testing.T) {
	testfw.Begin(t)
	one, half := expr.IntegerValue(1), expr.FloatValue(0.5)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct {
		vals []expr.Value
		want string
	}{
		{[]expr.Value{one, expr.FloatValue(1)}, "expr.FloatValue 1"},
		{[]expr.Value{one, expr.FloatValue(1), expr.IntegerValue(2)}, "expr.FloatValue 3"},
		{[]expr.Value{one, one, expr.IntegerValue(2), expr.Null}, "expr.IntegerValue 3"},
		{[]expr.Value{quarter4166, expr.FloatValue(1 << 62), quarter4166 + 1}, "expr.FloatValue 9.223372036854776e+18"},
		{[]expr.Value{quarter4166, quarter4166, quarter4166 + 1}, overflow4166},
		{[]expr.Value{max4166, max4166, expr.IntegerValue(905), expr.IntegerValue(-2000)}, "expr.IntegerValue 9223372036854774712"},
		{[]expr.Value{max4166, max4166, half}, "expr.FloatValue 9.223372036854776e+18"},
		{[]expr.Value{days4166(1e14), days4166(1e14), days4166(9e13), days4166(-15e13)}, "expr.DurationValue P40000000000000D"},
		{[]expr.Value{days4166(1e14), days4166(1e14), days4166(9e13)}, overDuration4166},
		{[]expr.Value{days4166(1), days4166(1), seconds4166(86_400)}, "expr.DurationValue P1DT24H"},
	} {
		orders4166(tc.vals, 0, func(vals []expr.Value) {
			params := map[string]expr.Value{"vs": expr.ListValue(append([]expr.Value{}, vals...))}
			q := "UNWIND $vs AS x RETURN sum(DISTINCT x) AS s"
			if got := outcome4166(t, e, q, params); got != tc.want {
				t.Errorf("sum(DISTINCT) over %v: %s, want %s", vals, got, tc.want)
			}
		})
	}
	for q, want := range map[string]string{
		"UNWIND [1, 1.0] AS x RETURN DISTINCT x AS s":             "expr.IntegerValue 1",
		"UNWIND [1, 1.0] AS x RETURN x AS s, count(*) AS c":       "expr.IntegerValue 1",
		"UNWIND [1, 1.0] AS x RETURN max(DISTINCT x) AS s":        "expr.IntegerValue 1",
		"UNWIND [1, 1.0] AS x RETURN collect(DISTINCT x) AS s":    "expr.ListValue [1]",
		"UNWIND [1.0, 1] AS x RETURN count(DISTINCT x) AS s":      "expr.IntegerValue 1",
		"UNWIND [1.0, 1] AS x WITH DISTINCT x RETURN sum(x) AS s": "expr.FloatValue 1",
	} {
		if got := outcome4166(t, e, q, nil); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
}

// TestSumIndex_4166 sums the same integers in every order of creation through a bit-sliced
// index and without it. The index answers or declines, and the outcome is the same.
func TestSumIndex_4166(t *testing.T) {
	testfw.Begin(t)
	idx, scan := NewEngine(lpgtest.StringFloat64(t)), NewEngine(lpgtest.StringFloat64(t))
	label, served, declined := 0, 0, 0
	for _, tc := range []struct {
		vals []expr.Value
		want string
	}{
		{[]expr.Value{max4166, expr.IntegerValue(905), expr.IntegerValue(-2000)}, "expr.IntegerValue 9223372036854774712"},
		{[]expr.Value{max4166, expr.IntegerValue(1)}, overflow4166},
		{[]expr.Value{min4166, expr.IntegerValue(-1)}, overflow4166},
		{[]expr.Value{max4166, expr.IntegerValue(-1)}, "expr.IntegerValue 9223372036854775806"},
		{[]expr.Value{max4166, expr.IntegerValue(1), expr.FloatValue(0.5)}, "expr.FloatValue 9.223372036854776e+18"},
	} {
		orders4166(tc.vals, 0, func(vals []expr.Value) {
			label++
			l := fmt.Sprintf("L%d", label)
			q := "MATCH (n:" + l + ") RETURN sum(n.p) AS s"
			// A subtest, because bsiServed holds a snapshot until its test ends, and CREATE INDEX
			// waits for the snapshots that began before it.
			t.Run(l, func(t *testing.T) {
				testfw.Begin(t)
				for _, e := range []*Engine{idx, scan} {
					for _, v := range vals {
						res, err := e.RunAny(t.Context(), "CREATE (:"+l+" {p: $v})", map[string]any{"v": v})
						mustNoErr(t, err)
						mustNoErr(t, res.Err())
						mustNoErr(t, res.Close())
					}
					if e == idx {
						riMust(t, e, "CREATE INDEX FOR (n:"+l+") ON (n.p) OPTIONS {indexType: 'bsi'}")
						if !bsiPlanHas(t, e, q, nil, "NodeIndexAggregation") {
							t.Fatalf("no index aggregation for %s", q)
						}
						if bsiServed(t, e, q) {
							served++
						} else {
							declined++
						}
					}
					if got := outcome4166(t, e, q, nil); got != tc.want {
						t.Errorf("sum over %v (index %v): %s, want %s", vals, e == idx, got, tc.want)
					}
				}
			})
		})
	}
	if served == 0 || declined == 0 {
		t.Errorf("the index served %d sums and declined %d; want both", served, declined)
	}
}
