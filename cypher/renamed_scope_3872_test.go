package cypher_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// `WITH p AS c` ends the scope of p, so a subquery of a later clause that names p
// matches afresh (rmp #3872).
func TestRenamedNameIsUnboundInSubquery_3872(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{query: "MATCH p = () WITH p AS c WITH COUNT { MATCH (p) } AS p RETURN sum(p)", want: "4"},
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT COUNT { MATCH (p) } AS q", want: "2"},
		{query: "MATCH p = ()-->() WITH p AS c RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "MATCH (p) WITH p AS c RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "MATCH (p) WITH p AS c, 1 AS d RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "MATCH ()-[p]->() WITH p AS c RETURN DISTINCT COUNT { MATCH ()-[p]->() } AS p", want: "2"},
		{query: "MATCH ()-[p*1..1]->() WITH p AS c RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "UNWIND [1, 2] AS p WITH p AS c RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "UNWIND [1, 2] AS p WITH DISTINCT p AS c RETURN DISTINCT COUNT { MATCH (p) } AS p", want: "2"},
		{query: "UNWIND [1, 1] AS p WITH p AS c, count(*) AS n RETURN COUNT { MATCH (p) } AS p", want: "2"},
		{query: "UNWIND [1] AS p WITH p AS c WITH c AS d RETURN COUNT { MATCH (p), (c) } AS p", want: "4"},
		// The other subqueries, and the pattern comprehension.
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT EXISTS { MATCH (p:A) } AS p", want: "true"},
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT size(COLLECT { MATCH (p) RETURN p }) AS p", want: "2"},
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT size([(p)-->() | 1]) AS p", want: "2"},
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT size([p = ()-->() | p]) AS p", want: "2"},
		{query: "MATCH p = () WITH p AS c RETURN DISTINCT 1 + COUNT { MATCH (p) } AS p", want: "3"},
		// The other clauses.
		{query: "MATCH p = () WITH p AS c WITH c WHERE COUNT { MATCH (p) } = 2 RETURN count(c)", want: "2"},
		{query: "MATCH p = () WITH p AS c MATCH (x) WHERE COUNT { MATCH (p) } = 2 RETURN count(x)", want: "4"},
		{query: "UNWIND [1] AS p WITH p AS c CREATE (x:X {k: COUNT { MATCH (p) }}) RETURN x.k", want: "2"},
		{query: "MATCH p = () WITH p AS c ORDER BY COUNT { MATCH (x) }, length(p) RETURN count(c)", want: "2"},
		// A live name keeps its value.
		{query: "MATCH (n) RETURN DISTINCT COUNT { MATCH (n) } AS n", want: "1"},
		{query: "MATCH (n) WITH n AS c, n RETURN DISTINCT COUNT { MATCH (n) } AS n", want: "1"},
		// ORDER BY reads the name the projection renames.
		{query: "UNWIND [2, 1, 3] AS p WITH p AS c ORDER BY p RETURN collect(c)", want: "[1, 2, 3]"},
		{query: "UNWIND [2, 1, 3] AS p WITH p AS c ORDER BY p DESC LIMIT 2 RETURN collect(c)", want: "[3, 2]"},
		{query: "UNWIND [2, 1, 3] AS p WITH p AS c ORDER BY -p RETURN collect(c)", want: "[3, 2, 1]"},
		{query: "UNWIND [2, 1, 3] AS p WITH DISTINCT p AS c ORDER BY p RETURN collect(c)", want: "[1, 2, 3]"},
		{query: "UNWIND [2, 1, 3] AS p WITH p AS c, count(*) AS n ORDER BY p RETURN collect(c)", want: "[1, 2, 3]"},
		{query: "MATCH (p) WITH p AS c ORDER BY p.k DESC RETURN collect(c.k)", want: "[2, 1]"},
		{query: "MATCH (p) WITH DISTINCT p AS c ORDER BY p.k DESC RETURN collect(c.k)", want: "[2, 1]"},
		{query: "MATCH (p) WITH p AS c, count(*) AS n ORDER BY p.k DESC RETURN collect(c.k)", want: "[2, 1]"},
		{query: "UNWIND [2, 1, 3] AS p WITH p AS c ORDER BY p WHERE c < 3 RETURN collect(c)", want: "[1, 2]"},
		{query: "UNWIND [2, 1] AS p WITH p AS c, p AS d ORDER BY p RETURN collect(c + d)", want: "[2, 4]"},
		{query: "UNWIND [1, 2] AS p UNWIND [2, 1] AS c WITH p AS c, c AS p ORDER BY p, c RETURN collect([p, c])", want: "[[1, 1], [1, 2], [2, 1], [2, 2]]"},
	})
}
