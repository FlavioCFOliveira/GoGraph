package cypher_test

// cold_start_3355_bench_test.go — A/B witness for rmp #3355 (the first, cold
// execution of a point lookup: parse, plan compilation and the first build and
// drain of its operator tree). It uses the exported API only, so the same file
// measures any tree. The shapes are the Portal BASE point lookups of
// [BenchmarkPointLookupCachedPlan] (Q001), Q003 (a WHERE equality on an indexed
// property) and [BenchmarkTwoHopExpandCachedPlan].

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// coldShape is one cold-start case: the setup statements of its graph, its
// query and the parameters of execution i.
type coldShape struct {
	name   string
	setup  []string
	query  string
	params func(i int) map[string]any
}

func coldShapes() []coldShape {
	return []coldShape{
		{
			name: "PointLookup",
			setup: append([]string{
				`UNWIND range(0, 19999) AS i CREATE (:Contract {contractId: 'c' + toString(i), object: 'o' + toString(i), price: toFloat(i), signingDate: i, year: 2012 + i % 3})`,
			}, pointLookupSchema()...),
			query: `MATCH (c:Contract {contractId: $contractId})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded,
       c.signingDate AS signed, c.year AS year`,
			params: func(i int) map[string]any {
				return map[string]any{"contractId": fmt.Sprintf("c%d", (i*7919)%20000)}
			},
		},
		{
			name: "WhereEquality",
			setup: []string{
				`UNWIND range(0, 19999) AS i CREATE (:Entity {key: 'e' + toString(i), nif: 'n' + toString(i), name: 'x' + toString(i), names: ['a' + toString(i), 'b' + toString(i)]})`,
				`CREATE CONSTRAINT cs_entity_key FOR (n:Entity) REQUIRE n.key IS UNIQUE`,
				`CREATE INDEX cs_entity_nif FOR (n:Entity) ON (n.nif)`,
			},
			query: `MATCH (e:Entity)
WHERE e.nif = $nif
RETURN e.key AS key, e.name AS name, size(e.names) AS nameVariants`,
			params: func(i int) map[string]any {
				return map[string]any{"nif": fmt.Sprintf("n%d", (i*7919)%20000)}
			},
		},
		{
			name: "TwoHopExpand",
			setup: []string{
				`UNWIND range(0, 1999) AS i CREATE (:Person {key: 'p' + toString(i), name: 'n' + toString(i), age: i % 90, score: toFloat(i)})`,
				`CREATE CONSTRAINT bc_person_key FOR (n:Person) REQUIRE n.key IS UNIQUE`,
				`MATCH (a:Person) UNWIND [1, 7, 31] AS d
		 MATCH (b:Person {key: 'p' + toString((toInteger(substring(a.key, 1)) + d) % 2000)})
		 CREATE (a)-[:KNOWS]->(b)`,
			},
			query: `MATCH (a:Person {key: $key})-[:KNOWS]->(:Person)-[:KNOWS]->(c:Person)
RETURN c.name AS name, c.age AS age, c.score AS score`,
			params: func(i int) map[string]any {
				return map[string]any{"key": fmt.Sprintf("p%d", (i*7919)%2000)}
			},
		},
	}
}

// BenchmarkColdFirstExecution times only the first execution of a query, plan
// compilation included:
//   - FreshEngine: on a new engine over an unchanged, already-built graph, so the
//     plan cache and every engine-level memo are empty;
//   - FreshPlan: on one warm engine, with a query text made unique per iteration
//     (the last alias carries the iteration number), so the plan cache misses
//     while the engine-level state stays warm — the Portal BASE N=1 pass.
//
// Engine construction, the graph build and a forced GC before every timed
// execution are outside the timer: like the Portal BASE N=1 pass, each timed
// execution starts on a fresh GC cycle, so a collection triggered by the setup
// does not land inside one sample and the spread stays small. Run it with a
// fixed -benchtime (for example 300x): each iteration pays a full GC untimed.
func BenchmarkColdFirstExecution(b *testing.B) {
	for _, s := range coldShapes() {
		g := lpg.New[string, float64](adjlist.Config{})
		warm := cypher.NewEngine(g)
		for _, q := range s.setup {
			coldDrain(b, warm, q, nil)
		}
		// One execution of the shape outside the timer: graph-level structures (CSR,
		// label counts) are then built, as on an opened store.
		coldDrain(b, warm, s.query, s.params(0))
		b.Run(s.name+"/FreshEngine", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				e := cypher.NewEngine(g)
				p := s.params(i)
				runtime.GC()
				b.StartTimer()
				coldDrain(b, e, s.query, p)
			}
		})
		b.Run(s.name+"/FreshPlan", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				q := fmt.Sprintf("%s%d", s.query, i)
				p := s.params(i)
				runtime.GC()
				b.StartTimer()
				coldDrain(b, warm, q, p)
			}
		})
	}
}

// coldDrain runs q once on e and drains it; a parameterised run must return a
// row, so a shape that silently matches nothing cannot pass for fast.
func coldDrain(b *testing.B, e *cypher.Engine, q string, params map[string]any) {
	b.Helper()
	res, err := e.RunAny(context.Background(), q, params)
	if err != nil {
		b.Fatalf("%s: %v", q, err)
	}
	rows := 0
	for res.Next() {
		rows++
	}
	if err := res.Close(); err != nil {
		b.Fatal(err)
	}
	if params != nil && rows == 0 {
		b.Fatalf("%s: no rows", q)
	}
}
