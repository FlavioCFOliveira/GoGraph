package cypher_test

// build_cost_3338_bench_test.go — A/B witness for rmp #3338 (the per-execution
// cost of building the operator tree of a cached plan). It uses the exported API
// only, so the same file measures the code before and after the change. The point
// lookup it pairs with is [BenchmarkPointLookupCachedPlan].

import (
	"fmt"
	"testing"
)

// BenchmarkTwoHopExpandCachedPlan executes a two-hop expansion from a
// constraint-backed anchor, projecting three properties of the far endpoint, on
// one cached plan over an unchanged graph: 2 000 people, each knowing three
// others, so every execution returns nine rows.
func BenchmarkTwoHopExpandCachedPlan(b *testing.B) {
	eng := benchSetup(b,
		`UNWIND range(0, 1999) AS i CREATE (:Person {key: 'p' + toString(i), name: 'n' + toString(i), age: i % 90, score: toFloat(i)})`,
		`CREATE CONSTRAINT bc_person_key FOR (n:Person) REQUIRE n.key IS UNIQUE`,
		`MATCH (a:Person) UNWIND [1, 7, 31] AS d
		 MATCH (b:Person {key: 'p' + toString((toInteger(substring(a.key, 1)) + d) % 2000)})
		 CREATE (a)-[:KNOWS]->(b)`,
	)
	const q = `MATCH (a:Person {key: $key})-[:KNOWS]->(:Person)-[:KNOWS]->(c:Person)
RETURN c.name AS name, c.age AS age, c.score AS score`
	benchRunParallel(b, eng, q, func(i int) map[string]any {
		return map[string]any{"key": fmt.Sprintf("p%d", (i*7919)%2000)}
	})
}
