package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The names of a FOREACH are checked at compile time, in its list and in every clause of
// its body (rmp #3887).
func TestForeachNames_3887(t *testing.T) {
	testfw.Begin(t).Parallel()
	const undefined, bound, conflict, typ = "UndefinedVariable", "VariableAlreadyBound", "VariableTypeConflict", "InvalidArgumentType"
	checkScopeCases(t, []scopeCase{
		// The list.
		{query: "MATCH (a) FOREACH (c IN [()-->() | c.k] | SET a.w = 5) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [y] | SET a.w = 5) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [x] | SET a.w = 5) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [c IN [1] | y] | SET a.w = 5) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN COLLECT { MATCH (m) WHERE m.k = y RETURN m } | SET a.w = 5) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) WITH 1 AS z FOREACH (x IN [a] | CREATE (:Q)) RETURN 1 AS n", err: undefined},
		{query: "FOREACH (x IN [y] | CREATE (:Q {k: x}))", err: undefined},
		{query: "CALL { MATCH (a) FOREACH (x IN [y] | SET a.w = 5) RETURN 1 AS n } RETURN n", err: undefined},
		{query: "MATCH (a) CALL { FOREACH (x IN [a] | SET x.w = 5) RETURN 1 AS n } RETURN n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [count(a)] | SET a.w = 5) RETURN 1 AS n", err: "InvalidAggregation"},
		{query: "MATCH (a) FOREACH (x IN [$p] | SET a.w = x) RETURN 1 AS n", err: "MissingParameter"},
		// The body.
		{query: "MATCH (a) FOREACH (x IN [1] | SET a.w = y) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | SET y.w = 1) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | SET a += {w: y}) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | SET a = {w: [c IN [1] | y]}) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | SET a[y] = 1) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | SET y:Q) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | REMOVE y.k) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | REMOVE y:Q) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | DELETE y) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | DETACH DELETE y) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (:Q {k: y})) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (a)-[:T {k: y}]->(:Q)) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | MERGE (:Q {k: y})) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | MERGE (b:Q) ON CREATE SET b.w = y) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | MERGE (b:Q) ON MATCH SET b.w = y) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | FOREACH (z IN [y] | SET a.w = z)) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | FOREACH (z IN [x] | SET a.w = y)) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | FOREACH (z IN [1] | SET a.w = z) SET a.w = z) RETURN 1 AS n", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | SET a.w = $p) RETURN 1 AS n", err: "MissingParameter"},
		{query: "MATCH (a) FOREACH (x IN [1] | SET a.w = nofunc(1)) RETURN 1 AS n", err: "UnknownFunction"},
		{query: "MATCH (a) FOREACH (x IN [1] | SET x.k = 1) RETURN 1 AS n", err: typ},
		{query: "MATCH (a) FOREACH (a IN [1] | SET a.k = 1) RETURN 1 AS n", err: typ},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (x)) RETURN 1 AS n", err: conflict},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (a)-[:R]->(x)) RETURN 1 AS n", err: conflict},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (a:Q)) RETURN 1 AS n", err: bound},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (b) CREATE (b:Q)) RETURN 1 AS n", err: bound},
		// What the FOREACH binds ends with it.
		{query: "MATCH (a) FOREACH (x IN [1] | SET a.w = 5) RETURN x", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (b:Q)) RETURN b", err: undefined},
		{query: "MATCH (a) FOREACH (x IN [1] | CREATE (b:Q)) SET b.w = 5 RETURN 1 AS n", err: undefined},
		{query: "MATCH (a:A) FOREACH (x IN [1] | CREATE (b:Q)) CREATE (b:Q) RETURN COUNT { MATCH (m:Q) }", want: "2"},
		{query: "MATCH (a:A) FOREACH (x IN [1] | CREATE (b:Q)) FOREACH (x IN [2] | CREATE (b:Q)) RETURN COUNT { MATCH (m:Q) }", want: "2"},
		{query: "MATCH (a:A) FOREACH (a IN [7] | CREATE (:Q {k: a})) RETURN a.k + COLLECT { MATCH (m:Q) RETURN m.k }[0]", want: "8"},
		// What it may read.
		{query: "MATCH (a:A) FOREACH (x IN [a] | SET x.w = 5) RETURN a.w", want: "5"},
		{query: "MATCH (a:A) FOREACH (x IN [1] | CREATE (b:Q {k: x}) SET b.w = b.k + a.k CREATE (b)-[:T]->(a)) RETURN COLLECT { MATCH (m:Q)-[:T]->(a) RETURN m.w }", want: "[2]"},
		{query: "MATCH (a:A) FOREACH (x IN [1, 2] | FOREACH (x IN [x, 7 + x] | SET a.w = x)) RETURN a.w", want: "9"},
		{query: "MATCH (a:A) FOREACH (x IN [p = (a)-->() | length(p)] | SET a.w = x) RETURN a.w", want: "1"},
		{query: "MATCH (a:A) FOREACH (x IN [(a)-->(m) | m] | SET x.w = a.k) RETURN COUNT { MATCH ({w: 1}) }", want: "1"},
		{query: "MATCH (a:A) FOREACH (x IN CASE WHEN a.k = 1 THEN [1] ELSE [] END | SET a.w = x) RETURN a.w", want: "1"},
		{query: "MATCH (a:A) FOREACH (x IN null | SET a.w = 5) RETURN a.w", want: "null"},
		{query: "MATCH (a:A) FOREACH (x IN [1] | CREATE p = (:Q)-[:R]->(:Q) SET a.w = length(p)) RETURN a.w", want: "1"},
	})
}

// A refused FOREACH writes nothing.
func TestRefusedForeachWritesNothing_3887(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, droppedGraph)
	if _, _, err := run3040(t, eng, "MATCH (a) FOREACH (c IN [()-->() | c.k] | SET a.w = 5)"); err == nil || !strings.Contains(err.Error(), "UndefinedVariable") {
		t.Errorf("error %v, want UndefinedVariable", err)
	}
	if got := singleValue3040(t, eng, "MATCH (n) WHERE n.w IS NOT NULL RETURN count(n) AS c", "c"); got.String() != "0" {
		t.Errorf("%s nodes were written", got)
	}
}
