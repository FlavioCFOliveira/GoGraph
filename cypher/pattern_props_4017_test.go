package cypher_test

// pattern_props_4017_test.go — every key of the property map of a pattern restricts it
// (rmp #4017). The TCK has no scenario in which a later key decides, so a translator that
// read the first one alone passed all of it.
//
// Two more faults the TCK misses, a WHERE placed below the LIMIT of its WITH and a WITH
// that does not carry what its WHERE reads, are held by TestWithFiltersItsResults_3844.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// twoKeyGraph has, for each of the maps {k: 1, u: 1}, one entity that matches it, one that
// matches its first key alone and one that matches its second key alone.
const twoKeyGraph = `CREATE (a:P {id: 1, k: 1, u: 1}), (b:P {id: 2, k: 1, u: 2}), (c:P {id: 3, k: 2, u: 1}),
	(a)-[:R {id: 1, k: 1, u: 1}]->(a), (a)-[:R {id: 2, k: 1, u: 2}]->(b), (a)-[:R {id: 3, k: 2, u: 1}]->(c),
	(b)-[:R {id: 4, k: 1, u: 2}]->(a), (c)-[:R {id: 5, k: 2, u: 1}]->(a)`

func TestEveryKeyOfAPatternMapCounts_4017(t *testing.T) {
	testfw.Begin(t).Parallel()
	const m = "{k: 1, u: 1}"
	const swapped = "{u: 1, k: 1}"
	cases := make([]scopeCase, 0, 43)
	cases = append(cases,
		// All of the map is wrong together with one key: nothing matches.
		scopeCase{query: "MATCH (n:P {k: 1, u: 3}) RETURN count(n)", want: "0"},
		scopeCase{query: "MATCH (n:P {k: 3, u: 1}) RETURN count(n)", want: "0"},
		scopeCase{query: "MATCH (n:P {k: 1, u: 1, id: 2}) RETURN count(n)", want: "0"},
		scopeCase{query: "MATCH ()-[r:R {k: 1, u: 3}]->() RETURN count(r)", want: "0"},
		scopeCase{query: "MATCH ()-[r:R {k: 1, u: 1, id: 2}]->() RETURN count(r)", want: "0"},
	)
	for _, props := range []string{m, swapped} {
		cases = append(cases,
			scopeCase{query: "MATCH (n:P " + props + ") RETURN collect(n.id)", want: "[1]"},
			scopeCase{query: "MATCH (n " + props + ") RETURN collect(n.id)", want: "[1]"},
			scopeCase{query: "MATCH ()-[r:R " + props + "]->() RETURN collect(r.id)", want: "[1]"},
			scopeCase{query: "MATCH ()-[r:R " + props + "]-() RETURN collect(r.id)", want: "[1]"},
			scopeCase{query: "MATCH p = ()-[r:R " + props + "]->() RETURN collect(r.id)", want: "[1]"},
			scopeCase{query: "MATCH ()-[r:R*1..1 " + props + "]->() RETURN count(*)", want: "1"},
			scopeCase{query: "MATCH ()-[r:R]->(:P " + props + ") WITH r ORDER BY r.id RETURN collect(r.id)", want: "[1, 4, 5]"},
			scopeCase{query: "MATCH (:P " + props + ")-[r:R]->() WITH r ORDER BY r.id RETURN collect(r.id)", want: "[1, 2, 3]"},
			scopeCase{query: "MATCH (a:P {id: 2}) OPTIONAL MATCH (a)-[r:R]->(b " + props + ") RETURN collect(b.id)", want: "[1]"},
			scopeCase{query: "MATCH (a:P {id: 1}) OPTIONAL MATCH (a)-[:R]->(b:P " + props + ") RETURN collect(b.id)", want: "[1]"},
			scopeCase{query: "MATCH (a:P {id: 1}) OPTIONAL MATCH (a)-[r:R " + props + "]->() RETURN collect(r.id)", want: "[1]"},
			scopeCase{query: "MATCH (a:P) WHERE EXISTS { (a)-[:R]->(:P " + props + ") } RETURN count(a)", want: "3"},
			scopeCase{query: "MATCH (a:P) WHERE EXISTS { (a)-[:R " + props + "]->() } RETURN collect(a.id)", want: "[1]"},
			scopeCase{query: "MATCH (a:P {id: 1}) RETURN COUNT { MATCH (a)-[:R]->(:P " + props + ") }", want: "1"},
			scopeCase{query: "MATCH (a:P {id: 1}) RETURN size([(a)-[:R]->(b " + props + ") | b])", want: "1"},
			scopeCase{query: "MATCH (a:P {id: 1}) RETURN size([(a)-[r:R " + props + "]->() | r])", want: "1"},
			scopeCase{query: "MERGE (n:P " + props + ") RETURN collect(n.id)", want: "[1]"},
		)
	}
	// Values that another part of the pattern binds.
	cases = append(cases,
		scopeCase{query: "MATCH (a:P {id: 2}), (b:P {k: a.k, u: a.u}) RETURN collect(b.id)", want: "[2]"},
		scopeCase{query: "MATCH (a:P {id: 2})-[r:R]->(b), (c:P {k: b.k, u: a.u}) RETURN collect(c.id)", want: "[2]"},
		scopeCase{query: "MATCH (a:P {id: 1})-[r:R {k: a.k, u: a.u}]->() RETURN collect(r.id)", want: "[1]"},
		scopeCase{query: "UNWIND [1, 2] AS i MATCH (n:P {k: 1, u: i}) WITH n ORDER BY n.id RETURN collect(n.id)", want: "[1, 2]"},
	)
	checkCasesOn(t, twoKeyGraph, cases)
	t.Run("indexed", func(t *testing.T) {
		t.Parallel()
		eng := newEngine3040(t)
		mustRun3040(t, eng, twoKeyGraph)
		mustRun3040(t, eng, "CREATE INDEX p_k FOR (n:P) ON (n.k)")
		mustRun3040(t, eng, "CREATE INDEX p_u FOR (n:P) ON (n.u)")
		for _, c := range cases {
			cols, rows, err := run3040(t, eng, c.query)
			if err != nil || len(rows) != 1 {
				t.Errorf("%s: %d rows, %v", c.query, len(rows), err)
			} else if got := rows[0][cols[0]].String(); got != c.want {
				t.Errorf("%s = %s, want %s", c.query, got, c.want)
			}
		}
	})
}
