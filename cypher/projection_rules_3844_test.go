package cypher_test

// projection_rules_3844_test.go — what the parts of a WITH, a RETURN and a UNION see
// of one another (rmp #3844 to #3847).
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestWithFiltersItsResults_3844(t *testing.T) {
	testfw.Begin(t).Parallel()
	const a = "MATCH (a) WITH a.k AS k ORDER BY k "
	checkScopeCases(t, []scopeCase{
		{query: a + "LIMIT 1 WHERE k = 2 RETURN collect(k)", want: "[]"},
		{query: a + "LIMIT 1 WHERE k = 1 RETURN collect(k)", want: "[1]"},
		{query: a + "SKIP 1 WHERE k = 1 RETURN collect(k)", want: "[]"},
		{query: a + "SKIP 1 LIMIT 1 WHERE k = 2 RETURN collect(k)", want: "[2]"},
		{query: a + "WHERE k = 2 RETURN collect(k)", want: "[2]"},
		{query: "MATCH (a) WITH a ORDER BY a.k LIMIT 1 WHERE a.k = 2 RETURN count(a)", want: "0"},
		{query: "MATCH (a) WITH * ORDER BY a.k LIMIT 1 WHERE a.k = 2 RETURN count(a)", want: "0"},
		{query: "MATCH (a) WITH *, a.k AS k ORDER BY k LIMIT 1 WHERE k = 2 RETURN count(a)", want: "0"},
		{query: "WITH 1 AS x LIMIT 1 WHERE x = 1 RETURN x", want: "1"},
		// The variables bound before the clause (WithWhere7).
		{query: a + "LIMIT 1 WHERE a.k = 1 RETURN collect(k)", want: "[1]"},
		{query: a + "LIMIT 1 WHERE a.k = 2 RETURN collect(k)", want: "[]"},
		{query: a + "LIMIT 1 WHERE (a)-[:R]->() RETURN collect(k)", want: "[1]"},
		{query: a + "LIMIT 1 WHERE (a)-[:S]->() RETURN collect(k)", want: "[]"},
		{query: a + "LIMIT 1 WHERE EXISTS { MATCH (a)-[:S]->() } RETURN collect(k)", want: "[]"},
		{query: a + "LIMIT 1 WHERE a.k = 1 MATCH (a) RETURN count(a)", want: "2"},
		// DISTINCT and aggregation.
		{query: "MATCH (a), (c) WITH DISTINCT a.k AS k ORDER BY k LIMIT 1 WHERE k = 2 RETURN collect(k)", want: "[]"},
		{query: "MATCH (a), (c) WITH DISTINCT a.k AS k ORDER BY k LIMIT 1 WHERE a.k + 1 = 2 RETURN collect(k)", want: "[1]"},
		{query: "MATCH (a) WITH a.k AS k, count(*) AS n ORDER BY k LIMIT 1 WHERE k = 2 RETURN collect(k)", want: "[]"},
		{query: "MATCH (a:A) RETURN COUNT { MATCH (b) WITH b.k AS k ORDER BY k LIMIT 1 WHERE k = 2 RETURN k }", want: "0"},
	})
}

// The filter must read the value the clause returns, not compute another one.
func TestWithFiltersTheProjectedValue_3844(t *testing.T) {
	testfw.Begin(t).Parallel()
	const rows = "UNWIND range(1, 200) AS i WITH "
	checkScopeCases(t, []scopeCase{
		{query: rows + "rand() AS r WHERE r > 0.5 WITH r WHERE r <= 0.5 RETURN count(r)", want: "0"},
		{query: rows + "DISTINCT rand() AS r WHERE r > 0.5 WITH r WHERE r <= 0.5 RETURN count(r)", want: "0"},
		{query: rows + "[rand()] AS r WHERE r[0] > 0.5 WITH r WHERE r[0] <= 0.5 RETURN count(r)", want: "0"},
		{query: rows + "*, rand() AS r WHERE r > 0.5 AND i > 0 WITH r WHERE r <= 0.5 RETURN count(r)", want: "0"},
	})
}

func TestWhereAfterCollapse_3845(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		undefined = "UndefinedVariable"
		grouped   = "MATCH (a) WITH a.k AS k, count(*) AS n WHERE "
		distinct  = "MATCH (a) WITH DISTINCT a.k AS k WHERE "
	)
	cases := make([]scopeCase, 0, 36)
	for _, with := range []string{grouped, distinct} {
		cases = append(cases,
			scopeCase{query: with + "a.j = 1 RETURN count(*)", err: undefined},
			scopeCase{query: with + "a IS NOT NULL RETURN count(*)", err: undefined},
			scopeCase{query: with + "(a)-->() RETURN count(*)", err: undefined},
			scopeCase{query: with + "k = 1 OR id(a) = 1 RETURN count(*)", err: undefined},
			scopeCase{query: with + "EXISTS { MATCH (x) WHERE x.k = a.k } RETURN count(*)", err: undefined},
			scopeCase{query: with + "size([(x {k: a.k})-->() | 1]) > 0 RETURN count(*)", err: undefined},
			// A projected expression is its column.
			scopeCase{query: with + "a.k = k RETURN count(*)", want: "2"},
			scopeCase{query: with + "a.k + 1 = 2 RETURN collect(k)", want: "[1]"},
			scopeCase{query: with + "[x IN [a.k] | x] = [1] RETURN collect(k)", want: "[1]"},
			scopeCase{query: with + "k = 1 RETURN collect(k)", want: "[1]"},
			// A subquery binds the name anew.
			scopeCase{query: with + "EXISTS { MATCH (a) WHERE a.k = k + 1 } RETURN collect(k)", want: "[1]"},
		)
	}
	checkScopeCases(t, append(cases,
		scopeCase{query: "MATCH (a:A) WITH DISTINCT 1 AS k WHERE EXISTS { MATCH (a) WHERE a.k = 2 } RETURN count(k)", want: "1"},
		scopeCase{query: "MATCH (a) WITH a, count(*) AS n WHERE a.k = 1 RETURN collect(a.k)", want: "[1]"},
		scopeCase{query: "MATCH (a) WITH a AS b, count(*) AS n WHERE a.k = 1 RETURN collect(b.k)", want: "[1]"},
		scopeCase{query: "MATCH (a) WITH *, count(*) AS n WHERE a.k = 1 RETURN collect(a.k)", want: "[1]"},
		scopeCase{query: "MATCH (a) RETURN DISTINCT a.k AS k ORDER BY size([(x {k: a.k})-->() | 1])", err: undefined},
		// An undefined variable in the property map of a pattern read as null.
		scopeCase{query: "MATCH (n {k: zz}) RETURN count(n)", err: undefined},
		scopeCase{query: "OPTIONAL MATCH ()-[r {k: zz}]->() RETURN count(r)", err: undefined},
		scopeCase{query: "MATCH (n) WHERE (n)-->({k: zz}) RETURN count(n)", err: undefined},
		scopeCase{query: "MATCH (n) RETURN size([(n)-->({k: zz}) | 1])", err: undefined},
		scopeCase{query: "MATCH (n) WHERE EXISTS { (n)-->({k: zz}) } RETURN count(n)", err: undefined},
		scopeCase{query: "MATCH (n) RETURN sum(COUNT { (n)-->({k: zz}) })", err: undefined},
		scopeCase{query: "MERGE (n:Q {k: zz}) RETURN n", err: undefined},
		scopeCase{query: "CREATE (n:Q {k: zz}) RETURN n", err: undefined},
		scopeCase{query: "MATCH (a:A), (b {k: a.k + 1}) RETURN count(b)", want: "1"},
	))
}

func TestLoneStarIsAnalysed_3846(t *testing.T) {
	testfw.Begin(t).Parallel()
	const undefined = "UndefinedVariable"
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (n) RETURN * ORDER BY zz", err: undefined},
		{query: "MATCH (n) RETURN DISTINCT * ORDER BY zz", err: undefined},
		{query: "MATCH (n) RETURN * SKIP zz", err: undefined},
		{query: "MATCH (n) RETURN * LIMIT zz", err: undefined},
		{query: "MATCH (n) RETURN * LIMIT n.k", err: "InvalidArgumentType"},
		{query: "MATCH (n) RETURN * LIMIT -1", err: "NegativeIntegerArgument"},
		{query: "MATCH (n) RETURN * ORDER BY count(*)", err: "InvalidAggregation"},
		{query: "CALL { MATCH (n) RETURN * ORDER BY zz } RETURN n", err: undefined},
		{query: "MATCH (n) WHERE EXISTS { MATCH (n) RETURN * ORDER BY zz } RETURN n", err: undefined},
		{query: "MATCH (n) WITH * ORDER BY zz RETURN n", err: undefined},
		{query: "MATCH (n) WITH * WHERE zz = 1 RETURN n", err: undefined},
		{query: "MATCH (n) WITH * LIMIT zz RETURN n", err: undefined},
		{query: "CALL { MATCH (n) RETURN * ORDER BY n.k DESC LIMIT 1 } RETURN n.k", want: "2"},
		{query: "CALL { MATCH (n), (m) RETURN DISTINCT * ORDER BY n.k DESC, m.k LIMIT 1 } RETURN n.k - m.k", want: "1"},
	})
}

func TestUnionColumns_3847(t *testing.T) {
	testfw.Begin(t).Parallel()
	const different = "DifferentColumnsInUnion"
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (n) RETURN * UNION MATCH (m) RETURN *", err: different},
		{query: "MATCH (n) RETURN * UNION ALL MATCH (m) RETURN *", err: different},
		{query: "MATCH (n), (m) RETURN * UNION MATCH (n) RETURN *", err: different},
		{query: "MATCH (n) RETURN * UNION MATCH (n) RETURN * UNION MATCH (m) RETURN *", err: different},
		{query: "MATCH (n) RETURN * UNION RETURN 1 AS m", err: different},
		{query: "CALL { MATCH (n) RETURN * UNION MATCH (m) RETURN * } RETURN 1", err: different},
		{query: "RETURN COUNT { MATCH (n) RETURN * UNION MATCH (m) RETURN * }", err: different},
		{query: "RETURN EXISTS { MATCH (n) RETURN * UNION MATCH (m) RETURN * }", err: different},
		// Names without AS.
		{query: "MATCH (n) RETURN n UNION MATCH (m) RETURN m", err: different},
		{query: "MATCH (n) RETURN n.k UNION MATCH (m) RETURN m.k", err: different},
		{query: "RETURN 1 AS a UNION RETURN 2", err: different},
		{query: "RETURN COLLECT { MATCH (n) RETURN n.k UNION MATCH (m) RETURN m.k }", err: different},
		{query: "CALL { MATCH (n) RETURN * UNION MATCH (n) RETURN * } RETURN count(n)", want: "2"},
		{query: "CALL { MATCH (n) RETURN * UNION ALL MATCH (n) RETURN n } RETURN count(n)", want: "4"},
		{query: "CALL { MATCH (n) RETURN *, 1 AS y UNION MATCH (n) RETURN n, 1 AS y } RETURN count(n)", want: "2"},
		{query: "CALL { MATCH (n) RETURN n.k AS k UNION MATCH (m) RETURN m.k AS k } RETURN sum(k)", want: "3"},
		{query: "MATCH (n:A) RETURN n.k UNION MATCH (n) RETURN n.k LIMIT 1", want: "1"},
	})
}
