package cypher

// seek_in_list_4215_test.go — a filter `n.k IN list`, and an OR of equalities, whose keys are of
// any kind, reads the nodes that an index gives and no others (rmp #4215).
//
// Layer: short.

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// indexed4215 returns an engine over n nodes :N with the integer k, the float f and the string
// s, each with an index.
func indexed4215(t *testing.T, n int) *Engine {
	t.Helper()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	for _, q := range []string{
		"CREATE INDEX FOR (n:N) ON (n.k)", "CREATE INDEX FOR (n:N) ON (n.f)", "CREATE INDEX FOR (n:N) ON (n.s)",
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {k: i, f: i + 0.5, s: 'key-' + i, v: i})", n-1),
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return e
}

// TestInListSeeks_4215: EXPLAIN shows the seek, in its physical and in its logical form, and
// shows the scan in both for a list that the index does not answer or that is too long.
func TestInListSeeks_4215(t *testing.T) {
	testfw.Begin(t)
	e := indexed4215(t, 1000)
	long := make(expr.ListValue, 101) // a tenth of the label is 100
	for i := range long {
		long[i] = expr.IntegerValue(i)
	}
	params := map[string]expr.Value{
		"i": expr.ListValue{expr.IntegerValue(5), expr.IntegerValue(7)}, "f": expr.ListValue{expr.FloatValue(5.5), expr.FloatValue(7)},
		"s": expr.ListValue{expr.StringValue("key-5"), expr.StringValue("key-7")}, "x": expr.IntegerValue(5),
		"nothing": expr.Null, "text": expr.StringValue("a"),
		"one": expr.IntegerValue(5), "none": expr.ListValue{}, "long": long, "atMost": long[:100],
		"mixed": expr.ListValue{expr.IntegerValue(5), expr.StringValue("a"), expr.Null, expr.BoolValue(true), expr.NewDate(2020, 1, 1)},
		"map":   expr.ListValue{expr.IntegerValue(5), expr.MapValue{"a": expr.IntegerValue(1)}},
		"lists": expr.ListValue{expr.ListValue{expr.IntegerValue(1)}}, "texts": expr.ListValue{expr.ListValue{expr.StringValue("a")}},
	}
	for _, tc := range []struct {
		where string
		seek  bool
	}{
		{"n.k IN [5, 7]", true}, {"n.k IN $i", true}, {"n.k = 5 OR n.k = 7", true}, {"n.k IN [5, $x]", true},
		{"n.f IN [5.5, 7.5]", true}, {"n.f IN $f", true}, {"n.f = 5.5 OR n.f = 7.5", true},
		{"n.s IN ['key-5', 'key-7']", true}, {"n.s IN $s", true}, {"n.s = 'key-5' OR n.s = 'key-7'", true},
		{"n.k IN [5]", true}, {"n.k IN [5, null]", true}, {"n.k IN [null]", true}, {"n.k IN $none", true}, {"n.k IN []", true},
		{"n.k IN [-1, 5]", true}, {"n.k IN [-1, -(5)]", true}, {"n.k IN [-$x, +5]", true}, {"n.k IN [- -5]", true},
		{"n.k = -1 OR n.k = -$x", true}, {"n.f IN [-5.5, 7]", true}, {"n.k IN [-$one, -$nothing]", true},
		{"n.k IN [-$text]", false}, {"n.k IN [5, -n.v]", false}, {"n.k IN [-(-9223372036854775808)]", false},
		{"n.k IN $mixed", true}, {"n.k IN $atMost", true}, {"n.k IN $texts", true},

		{"n.k IN $long", false}, {"n.k IN $one", false}, {"n.k IN $map", false}, {"n.k IN $lists", false},
		{"n.k IN [[1], [2]]", false}, {"n.k IN [5, n.v]", false}, {"n.v IN [5, 7]", false}, {"5 IN [n.k]", false},
		{"NOT n.k IN [5, 7]", false}, {"n.k = 5 OR n.v = 7", false},
	} {
		q := "MATCH (n:N) WHERE " + tc.where + " RETURN n.v AS v"
		physical, err := e.Explain(q, params)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		logical, err := e.ExplainLogical(q, params)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for _, plan := range []string{physical, logical} {
			if got := strings.Contains(plan, "NodeByIndexSeekSet"); got != tc.seek || got == strings.Contains(plan, "NodeByLabelScan") {
				t.Errorf("%s: seek %v, want %v:\n%s", tc.where, got, tc.seek, plan)
			}
		}
	}
	for hint, want := range map[string]string{"USING INDEX n:N(k)": "NodeByIndexSeekSet", "USING SCAN n:N": "NodeByLabelScan"} {
		q := "MATCH (n:N) " + hint + " WHERE n.k IN [5, 7] RETURN n.v AS v"
		if plan, err := e.Explain(q, nil); err != nil || !strings.Contains(plan, want) {
			t.Errorf("%s: no %s (%v):\n%s", hint, want, err, plan)
		}
	}
	// The hint lifts the budget.
	q := "MATCH (n:N) USING INDEX n:N(k) WHERE n.k IN $long RETURN n.v AS v"
	if plan, err := e.Explain(q, params); err != nil || !strings.Contains(plan, "NodeByIndexSeekSet") {
		t.Errorf("%s: no seek (%v):\n%s", q, err, plan)
	}
}

// TestSignedConstantsSeek_4215: a constant with a sign before it is a constant for the seek of one
// equality and for the seek of a range too, and the rows are those of the scan.
func TestSignedConstantsSeek_4215(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	scans := NewEngineWithOptions(g, EngineOptions{DisableIndexSeek: true, DisableRangeIndexSeek: true, DisableBitmapIntersection: true})
	for _, q := range []string{
		"CREATE INDEX FOR (n:N) ON (n.k)",
		"UNWIND range(-1000, 1000) AS i CREATE (:N {k: i, v: i})",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	params := map[string]expr.Value{"x": expr.IntegerValue(990), "f": expr.FloatValue(990)}
	for _, where := range []string{
		"n.k = -5", "n.k = -(5)", "n.k = -$x", "-$x = n.k", "n.k = -$f", "n.k = - -5", "n.k = +$x",
		"n.k < -990", "n.k < -$x", "n.k <= -$f", "-$x > n.k", "n.k >= -$x AND n.k < -980",
	} {
		q := "MATCH (n:N) WHERE " + where + " RETURN n.v AS v"
		plan, err := e.Explain(q, params)
		if err != nil || strings.Contains(plan, "NodeByLabelScan") {
			t.Errorf("%s: a scan (%v):\n%s", where, err, plan)
		}
		got, err := drain4171(e.Run(t.Context(), q, params))
		want, werr := drain4171(scans.Run(t.Context(), q, params))
		if err != nil || werr != nil || len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s:\n seek %v (%v)\n scan %v (%v)", where, got, err, want, werr)
		}
	}
}

// TestInListReadsItsNodesOnly_4215 counts the nodes read for two keys: two, whatever the size of
// the label.
func TestInListReadsItsNodesOnly_4215(t *testing.T) {
	testfw.Begin(t)
	for _, size := range []int{1000, 20000} {
		e := indexed4215(t, size)
		c := countNodeReads(t, e)
		for _, where := range []string{
			"n.k IN [5, 7]", "n.k = 5 OR n.k = 7", "n.f IN [5.5, 7.5]", "n.s IN ['key-5', 'key-7']", "n.s IN $s",
		} {
			c.reset()
			rows, err := drain4171(e.RunAny(t.Context(), "MATCH (n:N) WHERE "+where+" RETURN n.v + 0 AS v", map[string]any{"s": []any{"key-5", "key-7"}}))
			if err != nil || fmt.Sprint(rows) != "[[expr.IntegerValue:5] [expr.IntegerValue:7]]" {
				t.Fatalf("%d nodes, %s: %v (%v)", size, where, rows, err)
			}
			if got := c.whole.Load(); got != 2 {
				t.Errorf("%d nodes, %s: %d nodes read, want 2", size, where, got)
			}
		}
	}
}

// TestInListAgreesWithScan_4215 compares the seek with the scan over values and keys of every
// kind: equal numbers of two kinds, integers that no float holds, NaN, equal instants of two
// zones, lists, points and durations.
func TestInListAgreesWithScan_4215(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	seeks := NewEngine(g)
	scans := NewEngineWithOptions(g, EngineOptions{DisableIndexSeek: true, DisableRangeIndexSeek: true, DisableBitmapIntersection: true})
	kinds := []string{
		"1", "1.0", "2", "2.5", "-0.0", "0", "0.0/0.0", "1.0/0.0", "9007199254740992", "9007199254740993", "9007199254740992.0",
		"9223372036854775807", "9223372036854775807.0", "'1'", "'a'", "''", "'" + strings.Repeat("long", 200) + "'", "true", "false",
		"date('2020-01-01')", "localdatetime('2020-01-01T00:00')", "datetime('2020-01-01T12:00Z')", "datetime('2020-01-01T13:00+01:00')",
		"time('12:00Z')", "time('13:00+01:00')", "localtime('12:00')", "duration('P1D')", "duration('PT24H')",
		"['a', 'b']", "['a']", "[1, 2]", "[1.0, 2]", "[]", "[true]", "[date('2020-01-01')]",
		"point({x: 1, y: 2})", "point({x: 1.0, y: 2.0, z: 3})", "[point({x: 1, y: 2})]",
	}
	for i, kind := range []string{"hash", "btree"} {
		if _, err := rows4171(t.Context(), seeks, fmt.Sprintf("CREATE INDEX FOR (n:D%d) ON (n.p) OPTIONS {indexType: '%s'}", i, kind)); err != nil {
			t.Fatal(err)
		}
	}
	// Each value a few times among many others, so that a few keys stay within a tenth.
	const others = 1200
	for label := range 2 {
		var q strings.Builder
		fmt.Fprintf(&q, "UNWIND range(1, %d) AS i CREATE (:D%d:E {i: -i, p: 'other' + i}) WITH count(*) AS c CREATE (:D%d {i: 0})", others, label, label)
		for i := range 2 * len(kinds) {
			fmt.Fprintf(&q, ", (:D%d%s {i: %d, p: %s})", label, []string{"", ":E"}[r.IntN(2)], i+1, kinds[i%len(kinds)])
		}
		if _, err := rows4171(t.Context(), seeks, q.String()); err != nil {
			t.Fatal(err)
		}
	}
	sought, rows := 0, 0
	compare := func(q string, params map[string]any) {
		t.Helper()
		got, err := drain4171(seeks.RunAny(t.Context(), q, params))
		want, werr := drain4171(scans.RunAny(t.Context(), q, params))
		if err != nil || werr != nil || !slices.Equal(got, want) {
			t.Fatalf("%s %v:\n seek %v (%v)\n scan %v (%v)", q, params, got, err, want, werr)
		}
		rows += len(got)
	}
	for range testfw.AtLeast(r, 150) {
		keys := make([]string, r.IntN(5))
		for i := range keys {
			if keys[i] = kinds[r.IntN(len(kinds))]; r.IntN(8) == 0 {
				keys[i] = "null"
			}
			if i > 0 && r.IntN(6) == 0 {
				keys[i] = keys[0]
			}
		}
		pattern := fmt.Sprintf("(n:D%d)", r.IntN(2))
		if r.IntN(3) == 0 {
			pattern = fmt.Sprintf("(n:E:D%d)", r.IntN(2))
		}
		// A function call is no constant, so the keys come as a parameter too.
		compare(fmt.Sprintf("MATCH %s WHERE n.p IN [%s] RETURN n.i", pattern, strings.Join(keys, ", ")), nil)
		list, err := seeks.RunAny(t.Context(), "RETURN ["+strings.Join(keys, ", ")+"] AS l", nil)
		if err != nil || !list.Next() {
			t.Fatalf("%v: %v", keys, err)
		}
		values := list.ValueAt(0)
		if err := list.Close(); err != nil {
			t.Fatal(err)
		}
		params := map[string]any{"l": values}
		q := fmt.Sprintf("MATCH %s WHERE n.p IN $l RETURN n.i", pattern)
		compare(q, params)
		plan, err := seeks.Explain(q, map[string]expr.Value{"l": values})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(plan, "NodeByIndexSeekSet") {
			sought++
		}
		if ks, _ := values.(expr.ListValue); len(ks) > 1 {
			compare(fmt.Sprintf("MATCH %s WHERE n.p = $a OR n.p = $b RETURN n.i", pattern), map[string]any{"a": ks[0], "b": ks[1]})
		}
	}
	nan := expr.PointValue{SRID: 7203, X: math.NaN(), Y: 1}
	compare("MATCH (n:D0) WHERE n.p IN $l RETURN n.i", map[string]any{"l": expr.ListValue{nan, expr.IntegerValue(1)}})
	compare("MATCH (n:D0) WHERE n.p IN $l RETURN n.i", map[string]any{"l": expr.IntegerValue(1)})
	compare("MATCH (n:D0) WHERE n.p IN $l RETURN n.i", map[string]any{"l": nil})
	if sought < 30 || rows < 100 {
		t.Errorf("%d seeks and %d rows: the test shows little", sought, rows)
	}
}

// TestInListSeesOwnWrites_4215: the plan is made before the statement writes, and the seek
// starts after. It then finds more nodes than the planner counted, and gives them all.
func TestInListSeesOwnWrites_4215(t *testing.T) {
	testfw.Begin(t)
	for _, where := range []string{"n.s IN ['new', 'none']", "n.s = 'new' OR n.s = 'none'", "n.k IN [-1, 3]", "n.k IN $k"} {
		e := indexed4215(t, 100) // a budget of 10
		q := "UNWIND range(1, 50) AS i CREATE (:N {s: 'new', k: -1}) WITH count(*) AS c MATCH (n:N) WHERE " + where + " RETURN count(n) AS v"
		got, err := drain4171(e.RunAny(t.Context(), q, map[string]any{"k": []any{int64(-1), "x"}}))
		want := "[[expr.IntegerValue:50]]"
		if strings.Contains(where, "3") {
			want = "[[expr.IntegerValue:51]]"
		}
		if err != nil || fmt.Sprint(got) != want {
			t.Errorf("%s: %v (%v), want %s", where, got, err, want)
		}
	}
}
