package cypher_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The WHERE of an OPTIONAL MATCH reads every variable of the outer query, in an EXISTS
// too, whether the pattern names the variable or not (rmp #3886). A predicate that
// EXISTS states must keep the rows the same predicate keeps as a COUNT, which is
// evaluated on the whole row.
func TestOptionalWhereSeesOuterScope_3886(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, droppedGraph)
	outers := []struct{ clauses, value string }{ // value is an expression over the outer variable
		{"MATCH (v) MATCH (t)", "v.k"},
		{"MATCH (t) MATCH (v)", "v.k"},
		{"MATCH (v), (t)", "v.k"},
		{"UNWIND [1, 2, 3] AS v MATCH (t)", "v"},
		{"MATCH (z) WITH z.k AS v MATCH (t)", "v"},
		{"MATCH ()-[v]->() MATCH (t)", "startNode(v).k"},
		{"MATCH v = (:B)-->() MATCH (t)", "length(v)"},
		{"OPTIONAL MATCH (v) OPTIONAL MATCH (t)", "v.k"},
		{"MATCH (v) OPTIONAL MATCH (t:B)", "v.k"},
		{"OPTIONAL MATCH (v:Z) MATCH (t)", "v.k"},
	}
	patterns := []string{
		"(t), (u)", "(u), (t)", "(u)", "(t), (), (u)", "(t)-->(u)", "(u)-->(t)", "(t)-->()-->(u)", "(t:A)-->(u)", "(t {k: 1}), (u)",
		"(t)-->(u), (w)", "p = (t)-->(u)", "p = (t), (u)", "(t)-[*1..2]->(u)", "p = shortestPath((t)-[*]->(u:B))",
		"p = shortestPath((u:A)-[*]->(t))", "p = shortestPath((:A)-[*]->(u:B))",
	}
	bodies := []string{ // # is value
		"{ MATCH ({k: #}) }",
		"{ MATCH (m) WHERE m.k = # }",
		"{ MATCH (m) WHERE m.k = # + 1 }",
		"{ MATCH (m)-->({k: #}) WHERE m.k <> u.k }",
		"{ MATCH (m) WHERE EXISTS { MATCH ({k: #}) } AND m.k = 1 }",
		"{ MATCH (m) WITH m WHERE m.k = # RETURN m }",
		"{ MATCH (m {k: #}) RETURN m LIMIT 1 }",
		"{ (t)-->({k: #}) }",
	}
	matched := 0
	for i, o := range outers {
		for j, p := range patterns {
			for k, b := range bodies {
				body := strings.ReplaceAll(b, "#", o.value)
				stmt := func(pred string) string {
					return fmt.Sprintf("%s OPTIONAL MATCH %s WHERE %s RETURN [count(*), count(u), sum(u.k)] AS r", o.clauses, p, pred)
				}
				exists, count := stmt("EXISTS "+body), stmt("COUNT "+body+" > 0")
				if (i+j+k)%2 == 1 {
					exists, count = stmt("NOT EXISTS "+body), stmt("COUNT "+body+" = 0")
				}
				got, want := singleValue3040(t, eng, exists, "r").String(), singleValue3040(t, eng, count, "r").String()
				if got != want {
					t.Errorf("%s\n got %s, want %s", exists, got, want)
				}
				if !strings.Contains(want, ", 0, ") {
					matched++
				}
			}
		}
	}
	if matched < 300 {
		t.Errorf("only %d statements match a row", matched)
	}
}

func TestOptionalWhereOuterVariable_3886(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (v) MATCH (t) OPTIONAL MATCH (t), () WHERE EXISTS { MATCH ({k: v.k}) } RETURN count(*)", want: "8"},
		{query: "MATCH (v) MATCH (t) OPTIONAL MATCH (t), (u) WHERE EXISTS { (v:A)-->() } RETURN count(u)", want: "4"},
		{query: "MATCH (v) MATCH (t) OPTIONAL MATCH (t)-->(u) WHERE EXISTS { MATCH (v)-->(u) } RETURN count(u)", want: "2"},
		{query: "MATCH (v) MATCH (t) OPTIONAL MATCH (t)-->(u) WHERE EXISTS { MATCH (m) WHERE m = v AND m.k = 1 } RETURN count(u)", want: "2"},
		{query: "MATCH ()-[v]->() MATCH (t) OPTIONAL MATCH (t), (u) WHERE EXISTS { MATCH (:A)-[v]->() } RETURN count(u)", want: "4"},
		{query: "MATCH (v:A) CALL { WITH v MATCH (t) OPTIONAL MATCH (t)-->(u) WHERE EXISTS { MATCH ({k: v.k}) } RETURN count(u) AS c } RETURN c", want: "2"},
		{query: "MATCH (v) MATCH (t) OPTIONAL MATCH (t {k: COUNT { MATCH ({k: v.k}) }})-->(u) RETURN count(u)", want: "2"},
		{query: "MATCH (v) MATCH (t) RETURN sum(COUNT { OPTIONAL MATCH (t), (u) WHERE EXISTS { MATCH ({k: v.k}) } RETURN u })", want: "8"},
		// A name that WITH dropped is not visible.
		{query: "MATCH (v:A) WITH 1 AS x MATCH (t) OPTIONAL MATCH (t), (u) WHERE EXISTS { MATCH (v:B) } RETURN count(u)", want: "4"},
	})
}
