package cypher_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The path of a pattern comprehension has its value wherever the comprehension stands
// (rmp #3875).
func TestComprehensionPath_3875(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{query: "UNWIND [p = ()-[]-() | length(p)] AS x RETURN collect(x)", want: "[1, 1, 1, 1]"},
		{query: "UNWIND [p = (a)-[r]->(b) | length(p)] AS x RETURN collect(x)", want: "[1, 1]"},
		{query: "UNWIND [p = (:A)-[*1..2]->() | length(p)] AS x RETURN collect(x)", want: "[1, 2]"},
		{query: "UNWIND [p = (:A)<-[*2..2]-() | [n IN nodes(p) | n.k]] AS x RETURN x", want: "[1, 2, 1]"},
		{query: "UNWIND [p = ()-->()-->(:A) | [n IN nodes(p) | n.k]] AS x RETURN x", want: "[1, 2, 1]"},
		{query: "MATCH (a:A) WITH a UNWIND [p = (a)-->() | [n IN nodes(p) | n.k]] AS x RETURN x", want: "[1, 2]"},
		{query: "UNWIND [p = (:A)-->() WHERE length(p) = 1 | p] AS x RETURN length(x)", want: "1"},
		{query: "UNWIND [p = (:A)-->() WHERE length(p) = 2 | p] AS x RETURN count(x)", want: "0"},
		{query: "MATCH (n:A) WHERE [p = ()-->() | length(p)] = [1, 1] RETURN n.k", want: "1"},
		{query: "MATCH (n:A) WITH n WHERE [p = (n)-->() | length(p)] = [1] RETURN n.k", want: "1"},
		{query: "MATCH (n:A) RETURN [x IN [1] | [p = (n)-->() | length(p)]] AS l", want: "[[1]]"},
		{query: "MATCH (n:A) RETURN CASE WHEN true THEN [p = (n)-->() | length(p)] END AS l", want: "[1]"},
		{query: "MATCH (n:A) SET n.z = [p = (n)-->() | length(p)] RETURN n.z", want: "[1]"},
		{query: "MATCH (n:A) CREATE (m:M {z: [p = (n)-->() | length(p)]}) RETURN m.z", want: "[1]"},
		{query: "CALL { UNWIND [p = ()-->() | length(p)] AS x RETURN x } RETURN sum(x)", want: "2"},
		{query: "UNWIND [p = (:A)-->() | COUNT { WITH p WHERE length(p) = 1 RETURN p }] AS x RETURN x", want: "1"},
		// A comprehension inside another one: its elements are its own.
		{query: "UNWIND [p = (:A)-->() | size([q = ()--() | length(p) + length(q)])] AS x RETURN x", want: "4"},
		{query: "UNWIND [p = (:A)-->() | COLLECT { UNWIND [q = (:B)-->() | length(p) + length(q)] AS y RETURN y }] AS x RETURN x", want: "[2]"},
		{query: "UNWIND [p = (:A)-->() | [q = (:B)-->() | length(p) + length(q)]] AS x RETURN x", want: "[2]"},
	})
}

// A comprehension that UNWIND evaluates gives the list a projection of it plans.
func TestComprehensionPathMatchesPlanned_3875(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (a:A {k: 1})-[:R {w: 1}]->(b:B {k: 2})-[:R {w: 2}]->(c:C {k: 3})-[:S {w: 3}]->(a), (b)-[:S {w: 4}]->(b), (a)-[:R {w: 5}]->(b), (:D {k: 4})")
	for _, pattern := range []string{
		"()-->()", "()<--()", "()--()", "(a)-[r]-(b)", "()-[*]->()", "()-[*]-()", "()<-[*2..3]-()", "(:A)-[*0..2]->()", "(:D)-[*0..1]-()",
		"()-[*0..1]->()-->()", "()-->()-[rs*1..2]-()<--()", "(a)-->(a)", "(a)-->()-->()-->(a)", "(:A)-[:R|S*..3]->(:C)", "(b:B)-[*1..2]-(b)",
	} {
		t.Run(pattern, func(t *testing.T) {
			list := func(q string) string {
				t.Helper()
				return singleValue3040(t, eng, q, "l").String()
			}
			comp := "[p = " + pattern + " | [length(p), [n IN nodes(p) | n.k], [r IN relationships(p) | r.w]]]"
			evaluated := list("UNWIND " + comp + " AS x WITH x ORDER BY x RETURN collect(x) AS l")
			planned := list("WITH " + comp + " AS xs UNWIND xs AS x WITH x ORDER BY x RETURN collect(x) AS l")
			matched := list("MATCH p = " + pattern + " WITH [length(p), [n IN nodes(p) | n.k], [r IN relationships(p) | r.w]] AS x ORDER BY x RETURN collect(x) AS l")
			if evaluated != planned || evaluated != matched || evaluated == "[]" {
				t.Errorf("evaluated %s\nplanned   %s\nmatched   %s", evaluated, planned, matched)
			}
		})
	}
}
