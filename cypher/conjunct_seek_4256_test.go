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

// TestConjunctSeeks_4256: EXPLAIN shows the seek where one condition is selective, also beside one that can
// fail (rmp #4264), and the scan elsewhere.
func TestConjunctSeeks_4256(t *testing.T) {
	testfw.Begin(t)
	e := indexed4215(t, 1000)
	for _, q := range []string{"CREATE INDEX FOR (n:N) ON (n.t) OPTIONS {indexType: 'btree'}", "MATCH (n:N) SET n.t = n.s"} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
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
		// The other condition can fail, and is not evaluated for the nodes that the seek leaves out.
		{"n.s = $s AND 1 / n.v > 0", "NodeByIndex"}, {"1 / n.v > 0 AND n.s = $s", "NodeByIndex"}, {"n.s = $s AND n.v", "NodeByIndex"}, {"n.s = $s AND n.s =~ 'k.*'", "NodeByIndex"},
		{"n.k IN $l AND 1 / n.v > 0", "NodeByIndex"}, {"n.s IN ['key-5', 'key-7'] AND 1 / n.v > 0", "NodeByIndex"}, {"n.t STARTS WITH 'key-99' AND 1 / n.v > 0", "NodeByIndex"},
		{"n.s = $s AND EXISTS { (n)-->() }", "NodeByIndex"}, {"n.s = $s AND abs(n.v) > 3", "NodeByIndex"},
		// A clock of the statement stands still, that of the host does not (rmp #4274).
		{"n.s = $s AND n.v < date().year", "NodeByIndex"}, {"n.k IN $l AND n.v < datetime.transaction().year", "NodeByIndex"}, {"n.s = $s AND n.v < timestamp()", "NodeByIndex"},
		{"n.s = $s AND n.v < datetime.realtime().year", "NodeByLabelScan"}, {"n.k IN $l AND n.v < date.realtime({timezone: 'UTC'}).year", "NodeByLabelScan"},
		// The other condition is not the same each time it is evaluated.
		{"n.s = $s AND rand() < 2", "NodeByLabelScan"}, {"n.s = $s AND 1 / n.v < rand() + 2", "NodeByLabelScan"}, {"n.k IN $l AND rand() < 2", "NodeByLabelScan"},
		{"n.s = $s AND COUNT { MATCH (n) WHERE rand() < 2 } > 0", "NodeByLabelScan"}, {"n.s = $s AND EXISTS { CALL db.labels() YIELD label RETURN label }", "NodeByLabelScan"},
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

// TestConjunctSeekAgreesWithScan_4256 compares rows with those of the scan over random conjunctions. A condition
// that fails on a node that the seek leaves out fails the scan only (rmp #4264).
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
	q.WriteString("UNWIND range(1, 2000) AS i CREATE (:N {i: -i, p: 'other' + i, q: 1000 + i, r: i % 3}) WITH count(*) AS c CREATE (:N), (:N {r: 0})")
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
	sought, rows, failed, spared := 0, 0, 0, 0
	for i := range testfw.AtLeast(r, 400) {
		cs := make([]string, 2+r.IntN(3))
		for i := range cs {
			cs[i] = "(" + condition() + ")"
		}
		failing, seek := r.IntN(6) == 0, 0
		if failing { // one that fails on some nodes, beside one that an index answers
			cs = []string{pick([]string{"n.r", "1 / n.r > 0", "n.p + 1 > 0", "n.p =~ '['"}), "n.p = " + pick([]string{"'a'", "'ab'", "'other5'", "$s"})}
			if seek = r.IntN(2); seek == 0 {
				cs[0], cs[1] = cs[1], cs[0]
			}
		}
		if i == 0 { // fails on the node without p and with r = 0, where the other condition is null
			cs, failing, seek = []string{"1 / n.r > 0", "n.p = 'other5'"}, true, 1
		}
		q := "MATCH (n:N) WHERE " + strings.Join(cs, " AND ") + " RETURN n.i"
		got, err := drain4171(seeks.RunAny(t.Context(), q, params))
		want, werr := drain4171(scans.RunAny(t.Context(), q, params))
		if err == nil && werr != nil && failing {
			// The rows are those of a scan that looks at the nodes of the seek alone.
			spared++
			want, werr = drain4171(scans.RunAny(t.Context(), "MATCH (n:N) WHERE "+cs[seek]+" WITH n WHERE "+cs[1-seek]+" RETURN n.i", params))
		}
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
	env.Logf("%d seeks, %d rows, %d errors, %d of the scan only", sought, rows, failed, spared)
	if sought == 0 || rows == 0 || failed == 0 || spared == 0 {
		t.Errorf("%d seeks, %d rows, %d errors, %d of the scan only: the comparison proves nothing", sought, rows, failed, spared)
	}
}

// BenchmarkConjunctSeek measures a selective indexed condition beside one that no index answers, which
// cannot fail or can (rmp #4264), over 20,000 nodes.
func BenchmarkConjunctSeek(b *testing.B) {
	e := NewEngineWithOptions(lpgtest.StringFloat64(b), EngineOptions{DisableParallelScan: true})
	for _, q := range []string{
		"CREATE INDEX FOR (n:N) ON (n.k)", "CREATE INDEX FOR (n:N) ON (n.s)", "CREATE INDEX FOR (n:N) ON (n.t) OPTIONS {indexType: 'btree'}",
		"UNWIND range(0, 19999) AS i CREATE (:N {k: i, s: 'key-' + i, t: 'key-' + i, v: i})",
	} {
		if _, err := rows4171(b.Context(), e, q); err != nil {
			b.Fatal(err)
		}
	}
	for _, c := range []struct{ name, seek string }{{"text", "n.s = 'key-5'"}, {"list", "n.k IN [5, 7]"}, {"prefix", "n.t STARTS WITH 'key-1999'"}, {"number", "n.k = 5"}} {
		for _, other := range []struct{ name, cond string }{{"total", "n.v > 0"}, {"fails", "1 / n.v >= 0"}} {
			q := "MATCH (n:N) WHERE " + c.seek + " AND " + other.cond + " RETURN n.v AS v"
			b.Run(c.name+"/"+other.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					rows, err := rows4171(b.Context(), e, q)
					if err != nil || len(rows) == 0 {
						b.Fatalf("%v (%v)", rows, err)
					}
				}
			})
		}
	}
}
