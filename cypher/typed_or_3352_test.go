package cypher

// typed_or_3352_test.go — rmp #3352: Q055's burst filter and NOT / AND / OR
// variants of it select, through the engine, exactly what the same filter
// selects when written so that no typed path applies; and the chunk grammar
// rejects a disjunction and a comparison between two properties.
//
// (The equivalence and counter tests that drove the typed row predicate over a
// read view directly exercised a path the paged engine declines, and were
// removed with the in-memory engine, rmp #3532.)
//
// Layer: short.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// q055Filter3352 is Q055's burst filter over (c1, c2), contractId a string.
const q055Filter3352 = "(c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId)) " +
	"AND c2.signingDate <= c1.signingDate + duration({days: 30})"

// TestRowTypedPredicate_OrNotInChunkGrammar pins that the chunk evaluator,
// whose verdict does not carry NULL, never parses the row-only shapes.
func TestRowTypedPredicate_OrNotInChunkGrammar(t *testing.T) {
	t.Parallel()
	schema := map[string]int{"n": 0, "m": 1}
	for _, src := range []string{"n.k = 1 OR n.k = 2", "n.k > m.k", "n.d = m.d"} {
		if _, ok := parseTypedPredicate(wherePredicate(t, src), schema, nil, funcs.DefaultRegistry, &buildOpts{}, true, false); ok {
			t.Fatalf("chunk grammar accepted %q", src)
		}
	}
}

// TestFilterTypedOr_MatchesReference is Q055's pairing through the engine with
// its whole filter and NOT / AND / OR variants of it, over colliding Dates,
// string, integer, missing and mismatched contract ids, missing Dates and
// Dates of another kind: each selects exactly what it selects when written so
// that no typed path applies.
func TestFilterTypedOr_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	mustRun(t, eng, "UNWIND range(0, 3) AS i CREATE (:Entity {key: i})")
	mustRun(t, eng, "MATCH (e:Entity) UNWIND range(0, 11) AS j "+
		"CREATE (:Contract {id: e.key * 100 + j, contractId: 'C-' + toString((e.key * 7 + j * 5) % 13), f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j % 5, f7: 'dddd', f8: 8, "+
		"signingDate: date('2012-01-31') + duration({days: ((e.key * 41 + j * 9) % 60) / 4 * 4})})-[:AWARDED_BY]->(e)")
	mustRun(t, eng, "MATCH (e:Entity) CREATE (:Contract {id: e.key * 100 + 90, contractId: 'C-1'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 91, signingDate: date('2012-02-04')})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 92, signingDate: date('2012-02-04'), contractId: 12})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 93, signingDate: localdatetime('2012-02-04T00:00'), contractId: 'C-2'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 94, signingDate: '2012-02-04', contractId: 'C-3'})-[:AWARDED_BY]->(e)")
	const head = "MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WITH b, collect(c) AS cs " +
		"UNWIND cs AS c1 UNWIND cs AS c2 WITH b, c1, c2 "
	const tail = " RETURN c1.id AS a, c2.id AS z ORDER BY a, z"
	const total = 4 * 17 * 17
	for _, f := range []string{
		q055Filter3352,
		"c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId)",
		"c2.signingDate = c1.signingDate OR c2.contractId = c1.contractId",
		"c2.signingDate <> c1.signingDate + duration({days: 4}) AND (c2.f6 < c1.f6 OR c2.contractId >= c1.contractId)",
		"NOT (c2.signingDate > c1.signingDate OR c2.contractId > c1.contractId)",
		"(c2.signingDate > c1.signingDate OR c2.contractId > c1.contractId) AND NOT c2.f6 = c1.f6",
		"NOT c2.signingDate = c1.signingDate OR c2.contractId < c1.contractId",
	} {
		fast := runRows(t, eng, head+"WHERE "+f+tail)
		ref := runRows(t, eng, head+"WHERE ("+f+") = true"+tail)
		if !slices.Equal(fast, ref) {
			t.Fatalf("%s selects %d rows %v, the reference selects %d rows %v", f, len(fast), fast, len(ref), ref)
		}
		if len(fast) == 0 || len(fast) == total {
			t.Fatalf("%s selects %d of %d rows: the fixture does not discriminate", f, len(fast), total)
		}
	}
}
