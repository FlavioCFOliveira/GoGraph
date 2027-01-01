package cypher_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// aggregateCalls are calls of every aggregate function. a is a node.
var aggregateCalls = []string{
	"count(*)", "count(a)", "count(DISTINCT a.k)", "sum(a.k)", "avg(a.k)", "min(a.k)", "max(a.k)", "collect(a.k)",
	"stDev(a.k)", "stDevP(a.k)", "percentileCont(a.k, 0.5)", "percentileDisc(a.k, 0.5)", "toString(1 + count(a))", "CASE WHEN a.k = 1 THEN count(a) END",
}

// perRowPlaces are the places of an expression that is evaluated for each row, element or
// match. # is the expression.
var perRowPlaces = []string{
	// Updating clauses.
	"MATCH (a) SET a.w = # RETURN 1 AS n",
	"MATCH (a) SET a += {w: #} RETURN 1 AS n",
	"MATCH (a) SET a = {w: #} RETURN 1 AS n",
	"MATCH (a) SET a[toString(#)] = 1 RETURN 1 AS n",
	"MATCH (a) SET a.w = [x IN [1] | #] RETURN 1 AS n",
	"MATCH (a) SET a.w = COUNT { MATCH (b) WHERE b.k = # } RETURN 1 AS n",
	"MATCH (a)-[r]->() SET r.w = # RETURN 1 AS n",
	"MATCH (a) REMOVE a[toString(#)] RETURN 1 AS n",
	"MATCH (a) DELETE [a, #][0] RETURN 1 AS n",
	"MATCH (a) DETACH DELETE [a, #][0] RETURN 1 AS n",
	"MATCH (a) CREATE (:Q {k: #}) RETURN 1 AS n",
	"MATCH (a) CREATE (a)-[:T {k: #}]->(:Q) RETURN 1 AS n",
	"MATCH (a) MERGE (:Q {k: #}) RETURN 1 AS n",
	"MATCH (a) MERGE (a)-[:T {k: #}]->(:Q) RETURN 1 AS n",
	"MATCH (a) MERGE (b:Q) ON CREATE SET b.k = # RETURN 1 AS n",
	"MATCH (a) MERGE (b:A) ON MATCH SET b.w = # RETURN 1 AS n",
	"MATCH (a) FOREACH (x IN [#] | SET a.w = 1) RETURN 1 AS n",
	"MATCH (a) FOREACH (x IN [1] | SET a.w = #) RETURN 1 AS n",
	"MATCH (a) FOREACH (x IN [1] | CREATE (:Q {k: #})) RETURN 1 AS n",
	"MATCH (a) FOREACH (x IN [1] | FOREACH (y IN [#] | SET a.w = 1)) RETURN 1 AS n",
	"MATCH (a) CALL { WITH a SET a.w = # RETURN 1 AS n } RETURN n",
	// Reading clauses.
	"MATCH (a) WHERE # = 1 RETURN 1 AS n",
	"MATCH (a) MATCH (b {k: #}) RETURN 1 AS n",
	"MATCH (a) MATCH (a)-[{w: #}]->() RETURN 1 AS n",
	"MATCH (a) MATCH (a)-[*1..2 {w: #}]->() RETURN 1 AS n",
	"MATCH (a) OPTIONAL MATCH (b {k: #}) RETURN 1 AS n",
	"MATCH (a) OPTIONAL MATCH (b) WHERE b.k = # RETURN 1 AS n",
	"MATCH (a) UNWIND [#] AS x RETURN 1 AS n",
	"MATCH (a) CALL db.labels() YIELD label WHERE label = # RETURN 1 AS n",
	"MATCH (a) WITH a WHERE # = 1 RETURN 1 AS n",
	"MATCH (a) WITH a, count(*) AS c WHERE a.k = [#] RETURN 1 AS n",
	// Parts of a projection.
	"MATCH (a) RETURN 1 AS n LIMIT #",
	"MATCH (a) RETURN 1 AS n SKIP #",
	"MATCH (a) WITH a LIMIT # RETURN 1 AS n",
	"MATCH (a) RETURN [x IN [1] | #] AS n",
	"MATCH (a) RETURN [x IN [1] WHERE # = 1] AS n",
	"MATCH (a) WITH [x IN [1] | #] AS n RETURN n",
	"MATCH (a) WITH *, [x IN [1] | #] AS n RETURN n",
	"MATCH (a) RETURN any(x IN [1] WHERE # = x) AS n",
	"MATCH (a) RETURN reduce(s = 0, x IN [1] | #) AS n",
	"MATCH (a) RETURN [(a)-->() | #] AS n",
	"MATCH (a) RETURN [(a)-->() WHERE # = 1 | 1] AS n",
	"MATCH (a) RETURN [(a)-->({k: #}) | 1] AS n",
	"MATCH (a) RETURN EXISTS { (a)-->({k: #}) } AS n",
	"MATCH (a) RETURN COUNT { MATCH (b {k: #}) } AS n",
	"MATCH (a) RETURN COUNT { MATCH (b) WHERE b.k = # } AS n",
	"MATCH (a) RETURN COLLECT { MATCH (b) WHERE b.k = # RETURN b.k } AS n",
	"MATCH (a) RETURN COLLECT { UNWIND [#] AS x RETURN x } AS n",
	"MATCH (a) RETURN 1 AS n ORDER BY #",
	"MATCH (a) WITH a ORDER BY # RETURN 1 AS n",
	"MATCH (a) RETURN DISTINCT a.k AS n ORDER BY #",
	"MATCH (a) RETURN count(a.j) AS n ORDER BY [x IN [1] | #]",
}

// An aggregate function is refused at compile time wherever its expression has no group
// to read, and the refused statement writes nothing (rmp #3889).
func TestAggregateWithoutGroupRefused_3889(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, droppedGraph)
	for _, place := range perRowPlaces {
		t.Run(place, func(t *testing.T) {
			for _, call := range aggregateCalls {
				q := strings.ReplaceAll(place, "#", call)
				_, rows, err := run3040(t, eng, q)
				// An undefined variable comes first: DISTINCT removes a.
				if err == nil || !strings.Contains(err.Error(), "SyntaxError.InvalidAggregation") && !strings.Contains(err.Error(), "SyntaxError.UndefinedVariable") {
					t.Errorf("%s: rows %v, error %v; want InvalidAggregation", q, rows, err)
				}
			}
		})
	}
	const state = "MATCH (n) OPTIONAL MATCH (n)-[r]->() WITH n, r ORDER BY n.k RETURN collect([labels(n), properties(n), type(r), properties(r)]) AS s"
	fresh := newEngine3040(t)
	mustRun3040(t, fresh, droppedGraph)
	if got, want := singleValue3040(t, eng, state, "s"), singleValue3040(t, fresh, state, "s"); got.String() != want.String() {
		t.Errorf("the refused statements wrote: %s, want %s", got, want)
	}
}

// The places where an aggregate stands for a group.
func TestAggregateOverGroupAccepted_3889(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (a) RETURN count(a) AS n ORDER BY 1 + count(a)", want: "2"},
		{query: "MATCH (a) WITH count(a) AS c ORDER BY count(a) RETURN c", want: "2"},
		{query: "MATCH (a) WITH *, count(*) AS c RETURN sum(c)", want: "2"},
		{query: "MATCH (a) RETURN [x IN collect(a.k) WHERE x > 1 | x * 2] AS n", want: "[4]"},
		{query: "MATCH (a) RETURN all(x IN collect(a.k) WHERE x > 0) AS n", want: "true"},
		{query: "MATCH (a) RETURN reduce(s = count(a), x IN collect(a.k) | s + x) AS n", want: "5"},
		{query: "MATCH (a) RETURN {c: count(a)}.c AS n", want: "2"},
		{query: "MATCH (a:A) WITH a, a {.k, c: count(a)} AS m RETURN m.c", want: "1"},
		{query: "MATCH (a) RETURN CASE WHEN count(a) = 2 THEN max(a.k) END AS n", want: "2"},
		{query: "MATCH (a) RETURN sum(size([(a)-->() | 1])) AS n", want: "2"},
		{query: "MATCH (a:A) SET a.w = COUNT { MATCH (b) RETURN count(b) } RETURN a.w", want: "1"},
		{query: "MATCH (a:A) SET a.w = COLLECT { MATCH (b) RETURN count(b) }[0] RETURN a.w", want: "2"},
		{query: "MATCH (a:A) SET a.w = EXISTS { MATCH (b) WITH count(b) AS c WHERE c > 1 RETURN c } RETURN a.w", want: "true"},
		{query: "MATCH (a:A) RETURN [x IN [1] | COLLECT { MATCH (b) RETURN count(b) }[0] + x] AS n", want: "[3]"},
		{query: "MATCH (a:A) CALL { MATCH (b) RETURN count(b) AS c } SET a.w = c RETURN a.w", want: "2"},
		{query: "MATCH (a) WITH count(a) AS c MATCH (b:A) SET b.w = c RETURN b.w", want: "2"},
	})
}

// A function of the host with the name of an aggregate is an ordinary call (rmp #3883).
func TestHostFunctionIsNoAggregate_3889(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), replacingRegistry{result: func(int64) expr.Value { return expr.IntegerValue(5) }})
	mustRun3040(t, eng, droppedGraph)
	if got := singleValue3040(t, eng, "MATCH (a:A) SET a.w = sum(a.k) RETURN a.w AS n", "n"); got.String() != "5" {
		t.Errorf("got %s, want 5", got)
	}
	if _, err := eng.RunInTxAny(context.Background(), "MATCH (a:A) SET a.w = count(*) RETURN a.w AS n", nil); err == nil {
		t.Error("count(*) is an aggregate in every registry")
	}
}
