package cypher

// conjunct_seek_4256_test.go — one indexed condition of a conjunction finds the nodes, and the others filter
// them (rmp #4256).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestConjunctSeeks_4256: EXPLAIN shows the seek where one condition is selective and none can fail, and
// the scan elsewhere.
func TestConjunctSeeks_4256(t *testing.T) {
	testfw.Begin(t)
	e := indexed4215(t, 1000)
	params := map[string]expr.Value{
		"i": expr.IntegerValue(5), "s": expr.StringValue("key-5"), "l": expr.ListValue{expr.IntegerValue(5), expr.IntegerValue(7)},
	}
	for _, tc := range []struct{ where, leaf string }{
		{"n.k = $i AND n.v > 3", "NodeByIndex"}, {"n.v > 3 AND n.k = $i", "NodeByIndex"}, {"n.k = 5 AND n.v > 3", "NodeByIndex"},
		{"n.s = $s AND n.v > 3", "NodeByIndex"}, {"n.v > 3 AND n.s = $s", "NodeByIndex"}, {"n.v > 3 AND n.s = 'key-5' AND n.v < 9", "NodeByIndex"},
		{"n.k IN $l AND n.v > 3", "NodeByIndex"}, {"n.v > 3 AND (n.s = 'key-5' OR n.s = 'key-7')", "NodeByIndex"},
		{"n.k > 990 AND n.v > 3", "NodeByIndex"}, {"n.k > 3 AND n.s = $s", "NodeByIndex"}, {"n.k > 3 AND n.s IN ['key-5'] AND n.v = 5", "NodeByIndex"},
		{"n.k = $i AND NOT n.v = 3 AND n.v IS NOT NULL AND n:N", "NodeByIndex"}, {"n.k = $i AND n.w STARTS WITH 'a'", "NodeByIndex"},

		{"n.k > 3 AND n.v > 3", "NodeByLabelScan"}, {"n.k = $i OR n.v > 3", "NodeByLabelScan"}, {"n.v = 5 AND n.w = 3", "NodeByLabelScan"},
		// The other condition could fail on a node that the seek does not give.
		{"n.s = $s AND 1 / n.v > 3", "NodeByLabelScan"}, {"n.s = $s AND n.v", "NodeByLabelScan"}, {"n.s = $s AND n.s =~ 'a'", "NodeByLabelScan"},
	} {
		q := "MATCH (n:N) WHERE " + tc.where + " RETURN n.v AS v"
		physical, err := e.Explain(q, params)
		logical, lerr := e.ExplainLogical(q, params)
		if err != nil || lerr != nil {
			t.Fatalf("%s: %v, %v", q, err, lerr)
		}
		for _, plan := range []string{physical, logical} {
			if !strings.Contains(plan, tc.leaf) {
				t.Errorf("%s: no %s:\n%s", tc.where, tc.leaf, plan)
			}
		}
	}
	for hint, want := range map[string]string{"USING INDEX n:N(k)": "NodeByIndex", "USING SCAN n:N": "NodeByLabelScan"} {
		q := "MATCH (n:N) " + hint + " WHERE n.k > 3 AND n.v = 5 RETURN n.v AS v"
		if plan, err := e.Explain(q, nil); err != nil || !strings.Contains(plan, want) {
			t.Errorf("%s: no %s (%v):\n%s", hint, want, err, plan)
		}
	}
}

// TestConjunctSeekReadsItsNodesOnly_4256 counts the nodes read: the same number whatever the size of the
// label, in a statement that reads and in one that writes.
func TestConjunctSeekReadsItsNodesOnly_4256(t *testing.T) {
	testfw.Begin(t)
	for _, size := range []int{1000, 20000} {
		e := indexed4215(t, size)
		c := countNodeReads(t, e)
		for _, where := range []string{"n.k = 5 AND n.v > 3", "n.v > 3 AND n.s = 'key-5'", "n.k >= 0 AND n.s IN ['key-5', 'none']"} {
			for _, end := range []string{"RETURN n.v + 0 AS v", "SET n.w = 1 RETURN n.v + 0 AS v"} {
				c.reset()
				rows, err := drain4171(e.RunAny(t.Context(), "MATCH (n:N) WHERE "+where+" "+end, nil))
				if err != nil || fmt.Sprint(rows) != "[[expr.IntegerValue:5]]" {
					t.Fatalf("%d nodes, %s %s: %v (%v)", size, where, end, rows, err)
				}
				if got := c.whole.Load(); got == 0 || got > 4 {
					t.Errorf("%d nodes, %s %s: %d nodes read, want one, at most a few times", size, where, end, got)
				}
			}
		}
	}
}

// TestConjunctSeekAgreesWithScan_4256 compares rows and errors with those of the scan over random conjunctions.
func TestConjunctSeekAgreesWithScan_4256(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	seeks := NewEngine(g)
	scans := NewEngineWithOptions(g, EngineOptions{DisableIndexSeek: true, DisableRangeIndexSeek: true, DisableBitmapIntersection: true})
	values := []string{"0", "1", "2", "2.0", "2.5", "0.0/0.0", "'a'", "'ab'", "''", "true", "date('2020-01-01')", "[1, 2]", "['a']", "null"}
	constants := []string{"0", "1", "2", "2.0", "2.5", "'a'", "'ab'", "''", "true", "null", "$i", "$s", "$d"}
	params := map[string]any{"i": int64(1), "s": "ab", "d": expr.NewDate(2020, 1, 1), "l": []any{int64(2), "a", nil}}
	var q strings.Builder
	q.WriteString("UNWIND range(1, 2000) AS i CREATE (:N {i: -i, p: 'other' + i, q: 1000 + i, r: i % 3}) WITH count(*) AS c CREATE (:N)")
	for i := range 80 {
		fmt.Fprintf(&q, ", (:N {i: %d", i)
		for _, prop := range []string{"p", "q", "r"} {
			if v := values[r.IntN(len(values))]; v != "null" {
				fmt.Fprintf(&q, ", %s: %s", prop, v)
			}
		}
		q.WriteString("})")
	}
	for _, q := range []string{"CREATE INDEX FOR (n:N) ON (n.p)", "CREATE INDEX FOR (n:N) ON (n.q) OPTIONS {indexType: 'btree'}", q.String()} {
		if _, err := rows4171(t.Context(), seeks, q); err != nil {
			t.Fatal(err)
		}
	}
	pick := func(from []string) string { return from[r.IntN(len(from))] }
	condition := func() string {
		prop := "n." + pick([]string{"p", "p", "q", "q", "r"})
		switch r.IntN(10) {
		case 0:
			return fmt.Sprintf("%s IN [%s, %s]", prop, pick(constants), pick(constants))
		case 1:
			return prop + " IN $l"
		case 2:
			return fmt.Sprintf("(%s = %s OR %s = %s)", prop, pick(constants), prop, pick(constants))
		case 3:
			return prop + pick([]string{" IS NULL", " IS NOT NULL", " STARTS WITH 'a'", " <> 1"})
		case 4:
			return pick([]string{"NOT ", "n.r = 1 OR "}) + fmt.Sprintf("%s = %s", prop, pick(constants))
		default:
			return fmt.Sprintf("%s %s %s", prop, pick([]string{"=", "=", "=", "<", ">="}), pick(constants))
		}
	}
	sought, rows, failed := 0, 0, 0
	for range testfw.AtLeast(r, 400) {
		cs := make([]string, 2+r.IntN(3))
		for i := range cs {
			cs[i] = "(" + condition() + ")"
		}
		if r.IntN(6) == 0 { // one that fails on some nodes, beside one that an index answers
			cs = []string{pick([]string{"n.r", "1 / n.r > 0", "n.p + 1 > 0", "n.p =~ '['"}), "n.p = " + pick([]string{"'a'", "'ab'", "'other5'", "$s"})}
			r.Shuffle(2, func(i, j int) { cs[i], cs[j] = cs[j], cs[i] })
		}
		q := "MATCH (n:N) WHERE " + strings.Join(cs, " AND ") + " RETURN n.i"
		got, err := drain4171(seeks.RunAny(t.Context(), q, params))
		want, werr := drain4171(scans.RunAny(t.Context(), q, params))
		if (err == nil) != (werr == nil) || err == nil && !slices.Equal(got, want) {
			t.Fatalf("%s:\n seek %v (%v)\n scan %v (%v)", q, got, err, want, werr)
		}
		if err != nil {
			failed++
			continue
		}
		rows += len(got)
		values := map[string]expr.Value{"i": expr.IntegerValue(1), "s": expr.StringValue("ab"), "d": expr.NewDate(2020, 1, 1), "l": expr.ListValue{expr.IntegerValue(2), expr.StringValue("a"), expr.Null}}
		if plan, err := seeks.Explain(q, values); err != nil {
			t.Fatal(err)
		} else if strings.Contains(plan, "NodeByIndex") {
			sought++
		}
	}
	env.Logf("%d seeks, %d rows, %d errors", sought, rows, failed)
	if sought == 0 || rows == 0 || failed == 0 {
		t.Errorf("%d seeks, %d rows, %d errors: the comparison proves nothing", sought, rows, failed)
	}
}
