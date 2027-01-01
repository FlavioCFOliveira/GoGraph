package cypher

// typed_row_bound_3343_test.go — rmp #3343: through the engine, Q076's
// conjunction of a node's Date property with a row-bound operand selects
// exactly what the same filter selects when written so that no typed path
// applies.
//
// (The equivalence, bound-once and allocation tests that drove the typed row
// predicate over a read view directly exercised a path the paged engine
// declines, and were removed with the in-memory engine, rmp #3532.)
//
// Layer: short.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// wherePredicate parses `MATCH (n) WHERE <pred> RETURN 1` and returns pred.
func wherePredicate(t *testing.T, pred string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("MATCH (n) WHERE " + pred + " RETURN 1")
	if err != nil {
		t.Fatalf("parse %q: %v", pred, err)
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || len(sq.ReadingClauses) == 0 {
		t.Fatalf("parse %q: %T", pred, q)
	}
	m, ok := sq.ReadingClauses[0].(*ast.Match)
	if !ok || m.Where == nil {
		t.Fatalf("parse %q: no WHERE", pred)
	}
	return m.Where.Predicate
}

// TestFilterRowDateConjunction_MatchesReference is Q076's third MATCH through
// the engine: the conjunction selects exactly what the reference, written so
// that no typed or unboxed path applies, selects — over Dates, missing values
// and stored values of other kinds.
func TestFilterRowDateConjunction_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	mustRun(t, eng, "UNWIND range(0, 5) AS i CREATE (:Entity {key: i})")
	mustRun(t, eng, "MATCH (e:Entity) UNWIND range(0, 23) AS j "+
		"CREATE (:Contract {id: e.key * 100 + j, kind: 'date', f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, "+
		"signingDate: date('2012-01-31') + duration({days: (e.key * 41 + j * 47) % 1100})})-[:AWARDED_TO]->(e), "+
		"(:Contract {id: e.key * 100 + 50 + j, signingDate: date('2012-01-31') + duration({days: (e.key * 23 + j * 31) % 1100})})-[:AWARDED_BY]->(e)")
	mustRun(t, eng, "MATCH (e:Entity) CREATE (:Contract {id: e.key * 100 + 90})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 91, signingDate: '2012-06-01'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 92, signingDate: localdatetime('2012-06-01T00:00')})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 93, signingDate: 15500})-[:AWARDED_BY]->(e)")
	const head = "MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract) WHERE c.kind = 'date' " +
		"WITH s, min(c.signingDate) AS firstSeen " +
		"MATCH (s)<-[:AWARDED_TO]-(c:Contract) WHERE c.signingDate < firstSeen + duration({months: 12}) " +
		"WITH s, firstSeen, count(c) AS captured " +
		"MATCH (s)<-[:AWARDED_BY]-(other:Contract) "
	fast := runRows(t, eng, head+"WHERE other.signingDate >= firstSeen AND other.signingDate < firstSeen + duration({months: 12}) "+
		"RETURN other.id AS id ORDER BY id")
	ref := runRows(t, eng, head+"WITH other, firstSeen, other.signingDate AS d, duration({months: 12}) AS y "+
		"WITH other, d, firstSeen, firstSeen + y AS fwd WHERE d >= firstSeen AND d < fwd RETURN other.id AS id ORDER BY id")
	if !slices.Equal(fast, ref) {
		t.Fatalf("the conjunction selects %v, the reference selects %v", fast, ref)
	}
	if len(fast) == 0 || len(fast) == 6*24 {
		t.Fatalf("the conjunction selects %d rows: the fixture does not discriminate", len(fast))
	}
}
