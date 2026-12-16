package cypher_test

// conformance_3215_3220_test.go — regression tests for the defects noticed
// during the #3204-#3214 unit:
//
//   - rmp #3215: a write through an alias of a node left the original
//     variable's row value stale for the rest of the statement.
//   - rmp #3216: DELETE / DETACH DELETE of a scalar silently did nothing.
//   - rmp #3217: a MERGE named path evaluated to its leading node.
//   - rmp #3219: a digit-led word such as `1f` was read as a variable.
//   - rmp #3220: `SET l[0].q = 1` did not parse.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func TestWriteThroughAliasIsVisible_3215(t *testing.T) {
	t.Parallel()
	cases := []struct {
		q, col string
		want   expr.Value
	}{
		{"CREATE (n) WITH n UNWIND [n] AS z SET z.p = 5 RETURN n.p AS v", "v", expr.IntegerValue(5)},
		{"CREATE (n) WITH n SET (CASE WHEN true THEN n END).p = 5 RETURN n.p AS v", "v", expr.IntegerValue(5)},
		{"CREATE (n) WITH n, {k: n} AS m SET m.k.p = 5 RETURN n.p AS v", "v", expr.IntegerValue(5)},
		{"CREATE (n) WITH n MATCH (m) SET m.p = 5 RETURN n.p AS v", "v", expr.IntegerValue(5)},
		{"CREATE (n {p: 1}) WITH n UNWIND [n] AS z REMOVE z.p RETURN n.p AS v", "v", expr.Null},
		{"CREATE (n) WITH n UNWIND [n] AS z SET z:L RETURN labels(n) AS v", "v", expr.ListValue{expr.StringValue("L")}},
		{"CREATE (n:L) WITH n UNWIND [n] AS z REMOVE z:L RETURN size(labels(n)) AS v", "v", expr.IntegerValue(0)},
		{"CREATE (n) WITH n UNWIND [n] AS z SET z = {q: 3} RETURN n.q AS v", "v", expr.IntegerValue(3)},
		{"CREATE ()-[r:T]->() WITH r UNWIND [r] AS z SET z.p = 4 RETURN r.p AS v", "v", expr.IntegerValue(4)},
	}
	for _, tc := range cases {
		eng := newEngine3040(t)
		if got := singleValue3040(t, eng, tc.q, tc.col); !sameValue3040(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestDeleteTargetKinds_3216(t *testing.T) {
	t.Parallel()
	invalid := []string{
		"UNWIND [1] AS x DETACH DELETE x",
		"UNWIND [1] AS x DELETE x",
		"UNWIND ['s'] AS x DELETE x",
		"UNWIND [[1]] AS x DETACH DELETE x",
		"UNWIND [{a: 1}] AS x DELETE x",
		"WITH {a: 1} AS m DETACH DELETE m.a",
		"CALL { RETURN 2 AS x } DETACH DELETE x",
	}
	for _, q := range invalid {
		eng := newEngine3040(t)
		mustRun3040(t, eng, "UNWIND range(1, 5) AS i CREATE (:V {i: i})")
		if _, _, err := run3040(t, eng, q); err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s: error %v, want InvalidArgumentType", q, err)
		}
		if got := singleValue3040(t, eng, "MATCH (n) RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(5)) {
			t.Errorf("%s: %v nodes left, want 5", q, got)
		}
	}
	valid := []struct {
		q           string
		nodes, rels int64
	}{
		{"UNWIND [null] AS x DELETE x", 0, 0},
		{"CREATE (n) WITH n UNWIND [n] AS x DELETE x", 0, 0},
		{"CREATE ()-[r:T]->() WITH r UNWIND [r] AS x DELETE x", 2, 0},
		{"CREATE p = ()-[:T]->() WITH p UNWIND [p] AS x DELETE x", 0, 0},
		{"CREATE p = ()-[:T]->() WITH p DETACH DELETE head([p])", 0, 0},
	}
	for _, tc := range valid {
		eng := newEngine3040(t)
		mustRun3040(t, eng, tc.q)
		if got := singleValue3040(t, eng, "MATCH (n) RETURN count(n) AS c", "c"); !sameValue3040(got, expr.IntegerValue(tc.nodes)) {
			t.Errorf("%s: %v nodes left, want %d", tc.q, got, tc.nodes)
		}
		if got := singleValue3040(t, eng, "MATCH ()-[r]->() RETURN count(r) AS c", "c"); !sameValue3040(got, expr.IntegerValue(tc.rels)) {
			t.Errorf("%s: %v relationships left, want %d", tc.q, got, tc.rels)
		}
	}
}

func TestMergeNamedPath_3217(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pattern string
		labels  string
		types   string
	}{
		{"(a:A1)-[:R]->(:B)", `["A1", "B"]`, `["R"]`},
		{"(a:A2)-[:R]->(:B)-[:S]->(:C)", `["A2", "B", "C"]`, `["R", "S"]`},
		{"(a:A3)<-[:R]-(:B)-[:S]->(:C)-[:R]->(:D)", `["A3", "B", "C", "D"]`, `["R", "S", "R"]`},
	}
	eng := newEngine3040(t)
	for _, tc := range cases {
		q := "MERGE p = " + tc.pattern + " RETURN length(p) AS l, [x IN nodes(p) | labels(x)[0]] AS ns, [r IN relationships(p) | type(r)] AS ts"
		// The first run creates the pattern, the second matches it.
		for _, branch := range []string{"create", "match"} {
			_, rows := mustRun3040(t, eng, q)
			if len(rows) != 1 {
				t.Fatalf("%s (%s): %d rows, want 1", q, branch, len(rows))
			}
			hops := int64(strings.Count(tc.types, ",") + 1)
			if got := rows[0]["l"]; !sameValue3040(got, expr.IntegerValue(hops)) {
				t.Errorf("%s (%s): length(p) = %v, want %d", q, branch, got, hops)
			}
			if got := rows[0]["ns"].String(); got != tc.labels {
				t.Errorf("%s (%s): nodes(p) labels = %s, want %s", q, branch, got, tc.labels)
			}
			if got := rows[0]["ts"].String(); got != tc.types {
				t.Errorf("%s (%s): relationships(p) types = %s, want %s", q, branch, got, tc.types)
			}
		}
	}
	// Both endpoints bound, incoming hop: the path runs a, b.
	mustRun3040(t, eng, "CREATE (:E), (:F)")
	q := "MATCH (a:E), (b:F) MERGE p = (a)<-[:R]-(b) RETURN [x IN nodes(p) | labels(x)[0]] AS ns"
	if got := singleValue3040(t, eng, q, "ns").String(); got != `["E", "F"]` {
		t.Errorf("%s = %s, want [\"E\", \"F\"]", q, got)
	}
}

func TestDigitLedWordIsNotAName_3219(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	for _, q := range []string{"RETURN 1f", "RETURN 1abc", "RETURN 1d AS x", "RETURN 1e", "RETURN 0f"} {
		_, _, err := run3040(t, eng, q)
		if err == nil || !strings.Contains(err.Error(), "invalid number literal") {
			t.Errorf("%s: error %v, want an invalid number literal syntax error", q, err)
		}
	}
	for _, tc := range []struct {
		q    string
		want expr.Value
	}{
		{"RETURN 1.5f AS v", expr.FloatValue(1.5)},
		{"RETURN 1e3d AS v", expr.FloatValue(1000)},
		{"RETURN 1e3 AS v", expr.FloatValue(1000)},
		{"RETURN 0x1F AS v", expr.IntegerValue(31)},
	} {
		if got := singleValue3040(t, eng, tc.q, "v"); !sameValue3040(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestSetSubscriptedPropertyTarget_3220(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE ({i: 1})")
	for _, tc := range []struct {
		q    string
		want expr.Value
	}{
		{"MATCH (n {i: 1}) WITH n, [n] AS l SET l[0].q = 1 RETURN n.q AS v", expr.IntegerValue(1)},
		{"MATCH (n {i: 1}) WITH n, {k: n} AS m SET m.k.r = 2 RETURN n.r AS v", expr.IntegerValue(2)},
		{"MATCH (n {i: 1}) WITH n, [[n]] AS l SET l[0][0].s = 3 RETURN n.s AS v", expr.IntegerValue(3)},
		{"MATCH (n {i: 1}) WITH n, [n, n] AS l SET l[0..1][0].t = 4 RETURN n.t AS v", expr.IntegerValue(4)},
		{"WITH [null] AS l SET l[0].q = 1 RETURN 1 AS v", expr.IntegerValue(1)},
	} {
		if got := singleValue3040(t, eng, tc.q, "v"); !sameValue3040(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
	if got := singleValue3040(t, eng, "MATCH (n {i: 1}) RETURN [n.q, n.r, n.s, n.t] AS v", "v").String(); got != "[1, 2, 3, 4]" {
		t.Errorf("written properties = %s, want [1, 2, 3, 4]", got)
	}
	for _, q := range []string{"WITH [1] AS l SET l[0].q = 1", "WITH [{a: 1}] AS l SET l[0].a.q = 1"} {
		if _, _, err := run3040(t, eng, q); err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s: error %v, want InvalidArgumentType", q, err)
		}
	}
}
