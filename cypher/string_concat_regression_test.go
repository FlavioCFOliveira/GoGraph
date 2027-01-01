package cypher_test

// string_concat_regression_test.go — regression gates for the two string and
// list concatenation operators:
//
//   - rmp #3365 (GitHub #32): STRING + non-STRING scalar converts the other
//     operand with toString() and concatenates, as Neo4j Cypher 5/25 does
//     (*String concatenation operators*). It returned null before (#1794).
//   - rmp #3368 (GitHub #35): the GQL concatenation operator || (ISO/IEC
//     39075:2024 GQL §20.23) concatenates two STRINGs or two LISTs, at the
//     precedence of +, and converts nothing. It failed to parse before.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// concatEngine returns an engine over an empty in-memory graph.
func concatEngine(tb testing.TB) *cypher.Engine {
	return cypher.NewEngine(lpgtest.StringFloat64(tb))
}

// concatScalar runs q and returns column r of its single row, or the error
// reported by Run or by iteration.
func concatScalar(t *testing.T, eng *cypher.Engine, q string) (expr.Value, error) {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Close() }()
	var v expr.Value
	rows := 0
	for res.Next() {
		v, _ = res.Record()["r"].(expr.Value)
		rows++
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	if rows != 1 {
		t.Fatalf("%s: got %d rows, want 1", q, rows)
	}
	return v, nil
}

// assertConcat requires every query in cases to return its expected value
// (nil meaning null).
func assertConcat(t *testing.T, cases []struct {
	q    string
	want expr.Value
}) {
	t.Helper()
	eng := concatEngine(t)
	for _, tc := range cases {
		t.Run(tc.q, func(t *testing.T) {
			got, err := concatScalar(t, eng, tc.q)
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.q, err)
			}
			if tc.want == nil {
				if !expr.IsNull(got) {
					t.Fatalf("%s: got %#v, want null", tc.q, got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s: got %#v, want %#v", tc.q, got, tc.want)
			}
		})
	}
}

// TestStringPlusScalar_ConcatenatesViaToString_3365 replaces
// TestStringNumberConcat_ReturnsNull_1794. On the old code every mixed
// STRING + scalar case returned null.
func TestStringPlusScalar_ConcatenatesViaToString_3365(t *testing.T) {
	t.Parallel()
	assertConcat(t, []struct {
		q    string
		want expr.Value
	}{
		{`RETURN 't' + 1 AS r`, expr.StringValue("t1")},
		{`RETURN 't' + 1.5 AS r`, expr.StringValue("t1.5")},
		{`RETURN 1 + 't' AS r`, expr.StringValue("1t")},
		{`RETURN 1.5 + 't' AS r`, expr.StringValue("1.5t")},
		{`RETURN 't' + true AS r`, expr.StringValue("ttrue")},
		{`RETURN false + 't' AS r`, expr.StringValue("falset")},
		{`RETURN 't' + 1.0 AS r`, expr.StringValue("t1.0")},
		{`RETURN 'd' + date('2024-01-02') AS r`, expr.StringValue("d2024-01-02")},
		{`RETURN 'count: ' + toString(5) AS r`, expr.StringValue("count: 5")},
		// null stays null.
		{`RETURN 't' + null AS r`, nil},
		{`RETURN null + 't' AS r`, nil},
		// LIST cases are unchanged: STRING + LIST appends or prepends.
		{`RETURN 'x' + [1] AS r`, expr.ListValue{expr.StringValue("x"), expr.IntegerValue(1)}},
		{`RETURN [1] + 'x' AS r`, expr.ListValue{expr.IntegerValue(1), expr.StringValue("x")}},
	})
}

// TestStringPlusUnprintable_3365 pins that an operand toString() refuses is an error; it
// was null before rmp #3920.
func TestStringPlusUnprintable_3365(t *testing.T) {
	t.Parallel()
	eng := concatEngine(t)
	res, err := eng.RunInTxAny(context.Background(), `CREATE (:A)-[:R]->(:B)`, nil)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = res.Close()
	for _, q := range []string{
		`RETURN 't' + {a: 1} AS r`,
		`RETURN {a: 1} + 't' AS r`,
		`RETURN 't' + point({x: 1, y: 2}) AS r`,
		`MATCH (n:A) RETURN 't' + n AS r`,
		`MATCH ()-[x:R]->() RETURN x + 't' AS r`,
		`MATCH p = (:A)-[:R]->(:B) RETURN 't' + p AS r`,
	} {
		var ee *expr.EvalError
		if got, err := concatScalar(t, eng, q); !errors.As(err, &ee) || !strings.HasPrefix(ee.Msg, "InvalidArgumentType:") {
			t.Errorf("%s: got %#v, error %v, want InvalidArgumentType", q, got, err)
		}
	}
}

// TestToStringEqualsEmptyStringPlus_3365 proves that toString(v) equals the
// empty STRING + v, and v + the empty STRING, for every kind toString()
// supports.
func TestToStringEqualsEmptyStringPlus_3365(t *testing.T) {
	t.Parallel()
	eng := concatEngine(t)
	for _, v := range []string{
		`'abc'`,
		`42`,
		`-7`,
		`1.5`,
		`1.0`,
		`1e300`,
		`true`,
		`false`,
		`date('2024-01-02')`,
		`localdatetime('2024-01-02T03:04:05.123')`,
		`datetime('2024-01-02T03:04:05+01:00')`,
		`localtime('03:04:05')`,
		`time('03:04:05Z')`,
		`duration('P1Y2M3DT4H5M6.5S')`,
	} {
		t.Run(v, func(t *testing.T) {
			q := `WITH ` + v + ` AS v RETURN [toString(v), '' + v, v + ''] AS r`
			got, err := concatScalar(t, eng, q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			l, ok := got.(expr.ListValue)
			if !ok || len(l) != 3 {
				t.Fatalf("%s: got %#v, want a 3-element list", q, got)
			}
			s, ok := l[0].(expr.StringValue)
			if !ok || s == "" {
				t.Fatalf("%s: toString returned %#v, want a non-empty STRING", q, l[0])
			}
			if l[1] != s || l[2] != s {
				t.Fatalf("%s: toString(v)=%q, '' + v=%#v, v + ''=%#v; want all equal", q, s, l[1], l[2])
			}
		})
	}
}

// TestDoubleBarConcat_3368 pins the || results. On the old code every query
// failed to parse (`unexpected "|"`).
func TestDoubleBarConcat_3368(t *testing.T) {
	t.Parallel()
	assertConcat(t, []struct {
		q    string
		want expr.Value
	}{
		{`RETURN 'Neo' || '4j' AS r`, expr.StringValue("Neo4j")},
		{`RETURN 'Alpha' || ' ' || 'Beta' AS r`, expr.StringValue("Alpha Beta")},
		{`RETURN [1, 2] || [3, 4] AS r`, expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2), expr.IntegerValue(3), expr.IntegerValue(4)}},
		{`RETURN [1, 2] || [3, null] AS r`, expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2), expr.IntegerValue(3), expr.Null}},
		{`RETURN 'Neo' || null AS r`, nil},
		{`RETURN null || [1] AS r`, nil},
		// Same precedence as +, left-associative.
		{`RETURN 'a' || 'b' + 'c' AS r`, expr.StringValue("abc")},
		{`RETURN 'a' + 'b' || 'c' AS r`, expr.StringValue("abc")},
		// Binds tighter than comparison and IN.
		{`RETURN 'a' || 'b' = 'ab' AS r`, expr.BoolValue(true)},
		{`RETURN 'a' || 'b' IN ['ab'] AS r`, expr.BoolValue(true)},
		// A single | keeps its meaning in comprehensions and reduce.
		{`RETURN [x IN ['a', 'b'] | x || '!'] AS r`, expr.ListValue{expr.StringValue("a!"), expr.StringValue("b!")}},
		{`RETURN reduce(s = '', x IN ['a', 'b'] | s || x) AS r`, expr.StringValue("ab")},
	})
}

// TestDoubleBarConcat_NoConversion_3368 pins the user decision: a non-STRING
// or mixed operand pair is a typed InvalidArgumentType error, never a
// conversion and never null.
func TestDoubleBarConcat_NoConversion_3368(t *testing.T) {
	t.Parallel()
	eng := concatEngine(t)
	for _, q := range []string{
		`RETURN 't' || 1 AS r`,
		`RETURN 1 || 't' AS r`,
		`RETURN 't' || [1] AS r`,
		`RETURN [1] || 't' AS r`,
		`RETURN 1 || 2 AS r`,
		`RETURN true || 't' AS r`,
	} {
		_, err := concatScalar(t, eng, q)
		var ee *expr.EvalError
		if !errors.As(err, &ee) || !strings.HasPrefix(ee.Msg, "InvalidArgumentType:") {
			t.Errorf("%s: got error %v, want a typed *expr.EvalError with prefix InvalidArgumentType:", q, err)
		}
	}
}

// TestConcatByteBudget_3365_3368 requires the doubling accumulators of the
// mixed "+" path and of "||" to fail with the same typed byte-budget
// *expr.EvalError as STRING + STRING (#1482). On the old code the "+" query
// completed with null and the "||" query failed to parse.
func TestConcatByteBudget_3365_3368(t *testing.T) {
	t.Parallel()
	eng := concatEngine(t)
	budgetErr := func(q string) string {
		_, err := concatScalar(t, eng, q)
		var ee *expr.EvalError
		if !errors.As(err, &ee) || !strings.Contains(ee.Msg, "string bytes") {
			t.Fatalf("%s: got %v, want the typed *expr.EvalError of the string byte budget", q, err)
		}
		return ee.Msg
	}
	ref := budgetErr(`RETURN reduce(s = 'x', i IN range(1, 64) | s + s) AS r`)
	for _, q := range []string{
		`RETURN reduce(s = 'x', i IN range(1, 64) | s + s + 1) AS r`,
		`RETURN reduce(s = 'x', i IN range(1, 64) | s || s) AS r`,
	} {
		if got := budgetErr(q); got != ref {
			t.Errorf("%s: error %q, want the STRING + STRING error %q", q, got, ref)
		}
	}
}
