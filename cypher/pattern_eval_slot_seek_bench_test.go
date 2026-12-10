package cypher

// pattern_eval_slot_seek_bench_test.go — rmp #3340 and #3341 on synthetic
// graphs shaped like their portal-base questions.
//
//   - BenchmarkIncomingPredicateHubSources is Q077's first MATCH where every
//     contract also has 64 :CLASSIFIED_AS relationships, so the incoming check
//     decides sources whose forward lists are long.
//   - BenchmarkBoundPairNegatedPredicate is Q050/Q051's anti-join: a pattern
//     predicate with both ends bound, under NOT, once per row.
//
// Layer: short (benchmarks run only under -bench).

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// hubSourceGraph builds entities entities, each awarded perEntity contracts
// (:Contract)-[:AWARDED_TO]->(:Entity), gives every tenth entity perEntity more
// contracts (:Contract)-[:AWARDED_BY]->(e), and links every contract to each of
// cpvs :CPV nodes before its award, so a contract's award is its last slot.
func hubSourceGraph(tb testing.TB, entities, perEntity, cpvs int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	for _, q := range []string{
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:Entity {key: i})", entities-1),
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:CPV {code: i})", cpvs-1),
		fmt.Sprintf("MATCH (e:Entity) UNWIND range(1, %d) AS j CREATE (:Contract {price: j, to: e.key})", perEntity),
		fmt.Sprintf("MATCH (e:Entity) WHERE e.key %% 10 = 0 UNWIND range(1, %d) AS j CREATE (:Contract {price: j, by: e.key})", perEntity),
		"MATCH (c:Contract), (v:CPV) CREATE (c)-[:CLASSIFIED_AS]->(v)",
		"MATCH (c:Contract), (e:Entity) WHERE c.to = e.key CREATE (c)-[:AWARDED_TO]->(e)",
		"MATCH (c:Contract), (e:Entity) WHERE c.by = e.key CREATE (c)-[:AWARDED_BY]->(e)",
	} {
		drainOne(tb, e, q)
	}
	return g
}

func BenchmarkIncomingPredicateHubSources(b *testing.B) {
	e := NewEngine(hubSourceGraph(b, 40, 100, 64))
	benchCount(b, e, q077Shape)
}

// invitedGraph builds entities entities and contracts contracts; contract j
// invites entities j, j+1 and j+2 (mod entities) and is awarded to entity
// 2j (mod entities), so some awards go to an invited entity and most do not.
func invitedGraph(tb testing.TB, entities, contracts int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	for _, q := range []string{
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:Entity {key: i})", entities-1),
		fmt.Sprintf("UNWIND range(0, %d) AS j CREATE (:Contract {id: j})", contracts-1),
		fmt.Sprintf("MATCH (c:Contract), (e:Entity) WHERE (e.key - c.id %% %d + %d) %% %d < 3 CREATE (c)-[:INVITED]->(e)", entities, entities, entities),
		fmt.Sprintf("MATCH (c:Contract), (e:Entity) WHERE e.key = (2 * c.id) %% %d CREATE (c)-[:AWARDED_TO]->(e)", entities),
	} {
		drainOne(tb, e, q)
	}
	return g
}

// q050Shape is Q050/Q051's anti-join, counted.
const q050Shape = `MATCH (c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE (c)-[:INVITED]->() AND NOT (c)-[:INVITED]->(s)
RETURN count(*)`

func BenchmarkBoundPairNegatedPredicate(b *testing.B) {
	e := NewEngine(invitedGraph(b, 100, 5000))
	benchCount(b, e, q050Shape)
}
