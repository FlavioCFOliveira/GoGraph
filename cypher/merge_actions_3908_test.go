package cypher_test

// merge_actions_3908_test.go — an ON CREATE or ON MATCH action of a MERGE writes what the
// SET clause of the same items writes (rmp #3908).
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// mergeActionParams are the parameters of the actions.
var mergeActionParams = map[string]any{"m": map[string]any{"k": nil, "z": int64(1)}, "null": nil, "n": int64(4)}

// mergeActionRun runs stmt over [twinRelSetup] in eng and returns what it returned and
// left; the message of an error is not compared, only that there is one.
func mergeActionRun(t *testing.T, eng *cypher.Engine, stmt string) (outcome string, failed bool) {
	t.Helper()
	projectionRows(t, eng, "MATCH (n) DETACH DELETE n")
	projectionRows(t, eng, twinRelSetup)
	rows, err := firstCells(eng, stmt, mergeActionParams)
	if err != nil {
		rows = "an error"
	}
	return rows + " / " + twinRelState(t, eng), err != nil
}

// TestMergeActionIsSet_3908 compares `MERGE … ON MATCH SET x` and `MERGE … ON CREATE SET x`,
// where that branch runs, with `MERGE … SET x`.
func TestMergeActionIsSet_3908(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	eng := deletedRelEngine(t, twinRelSetup)
	compare := func(drive, pattern, branch, items, target string) (failed bool) {
		t.Helper()
		items = strings.ReplaceAll(items, "@", target)
		ret := " SET " + items + " RETURN properties(" + target + ") AS p"
		stmt := drive + "MERGE " + pattern + " " + branch + ret
		got, _ := mergeActionRun(t, eng, stmt)
		want, failed := mergeActionRun(t, eng, drive+"MERGE "+pattern+ret)
		if got != want {
			t.Errorf("%s\n\tgot       %s\n\twith SET  %s", stmt, got, want)
		}
		return failed
	}

	// The forms that were wrong.
	for _, items := range []string{"@ = {k: null}", "@ += {k: null, z: 1}", "@.k = null", "@ = c", "@ += c", "@ = w"} {
		for _, p := range [][3]string{
			{"(a)-[s:R {i: 1}]->(b)", "ON MATCH", "s"},
			{"(a)-[s:R {i: 1, k: 7}]->(b)", "ON CREATE", "s"},
			{"(s:B {i: 1})", "ON MATCH", "s"},
			{"(s:B {i: 1, k: 7})", "ON CREATE", "s"},
			{"(m:B {i: 1})", "ON MATCH", "o"},
		} {
			compare(twinRelMatch+"WITH a, b, c, o, {k: null, z: 2} AS w ", p[0], p[1], items, p[2])
		}
	}

	// Any other: a target the pattern or an earlier clause binds, and a value of any kind.
	patterns := [][3]string{ // the text, for a properties map; one that matches; one that does not
		{"(a)-[s:R {%}]->(b)", "i: 1", "i: 7, k: 8"},
		{"(b)<-[s:R {%}]-(a)", "i: 2", "i: 7, k: 8"},
		{"(b)-[s:R {%}]-(a)", "i: 1", "i: 7, k: 8"},
		{"(a)-[s:R {%}]->(:B)", "i: 1", "i: 7, k: 8"},
		{"(:A)-[s:R {%}]->(b)", "i: 2", "i: 7, k: 8"},
		{"(b)<-[s:R {%}]-(a)-[:R {i: 2}]->(b)", "i: 1", "i: 7, k: 8"},
		{"(s:A {%})", "i: 0", "i: 7, k: 8"},
		{"(s:B {%})<-[:R {i: 1}]-(a)", "i: 1", "i: 7, k: 8"},
		{"(a)-[:R {i: 1}]->(s:B {%})", "i: 1", "i: 7, k: 8"},
	}
	drives := []string{
		"MATCH (a)-[o:R {i: 1}]->(b), (b)-[c:R {i: 2}]-(a) WITH a, b, c, o, % AS w WHERE a:A ",
		"MATCH (a:A)-[o:R {i: 1}]->(b), (a)-[c:R {i: 2}]->(b) OPTIONAL MATCH (b)-[:R]->(w) ",
		"MATCH (a:A)-[o:R {i: 1}]->(b), (a)-[c:R {i: 2}]->(b) UNWIND [%] AS w ",
	}
	values := []string{
		"{}", "{k: null}", "{z: 1, k: null}", "null", "$m", "$null", "$n", "c", "o", "a", "b", "w", "@",
		"properties(c)", "properties(@)", "c{.*, z: 1}", "{k: c.i}", "{k: @.k + 1}", "{z: @.none, k: 1}", "{k: $null}",
		"[1]", "7", "{k: [null]}", "CASE WHEN true THEN c END", "CASE WHEN false THEN c END", "head([c])", "startNode(c)",
	}
	items := []string{
		"@ = %", "@ += %", "@ = %", "@ += %", "@.k = %", "@.z = 7, @ += %", "@ = %, @.z = @.k", "@ += %, @.k = null", "@.k = null, @ += %",
		"@.k = null, @.z = @.k", "@.k = 7, @ += {z: @.k}", "@ = {k: null}, @.z = 1", "@.none = null",
	}
	pick := func(of []string) string { return of[rnd.IntN(len(of))] }
	const cases = 400
	failures := 0
	for range cases {
		p := patterns[rnd.IntN(len(patterns))]
		pattern, branch := strings.Replace(p[0], "%", p[1], 1), "ON MATCH"
		if rnd.IntN(2) == 0 {
			pattern, branch = strings.Replace(p[0], "%", p[2], 1), "ON CREATE"
		}
		drive := strings.Replace(pick(drives), "%", pick([]string{"{k: null, z: 2}", "null", "2", "[1]", "head([c])", "b"}), 1)
		if compare(drive, pattern, branch, strings.ReplaceAll(pick(items), "%", pick(values)), pick([]string{"s", "s", "s", "a", "b", "c", "o"})) {
			failures++
		}
	}
	if failures > cases*2/3 {
		t.Errorf("%d of %d statements fail, so little is compared", failures, cases)
	}
}
