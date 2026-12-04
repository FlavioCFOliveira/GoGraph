package cypher

// rel_index_columnar_3227_test.go — rmp #3227: the columnar expand chains
// (Projection and aggregation over Selection over Expand) planned
// `MATCH (a)-[r:T]->(b) WHERE … RETURN …` before the relationship index access
// paths of rmp #2166 were tried, and a far-endpoint Selection between a WHERE
// and its Expand hid the relationship predicate from them. Unhinted, each shape
// below must now read the index, and return what the plan without it returns.

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestRelIndex3227_UnhintedShapesUseTheIndex(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	riMust(t, eng, "UNWIND range(0, 999) AS i CREATE (:A {p: i})-[:T {p: i}]->(:B {p: i % 10})-[:U]->(:C)")
	riMust(t, eng, "CREATE INDEX FOR ()-[r:T]-() ON (r.p) OPTIONS {indexType: 'btree'}")
	riMust(t, eng, "CREATE LOOKUP INDEX FOR ()-[r]-() ON EACH type(r)")
	plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
	for _, tc := range []struct{ q, op string }{
		{"MATCH (a)-[r:T]->(b) WHERE r.p = 1 RETURN a.p, b.p", "DirectedRelationshipIndexSeek ["},
		{"MATCH (a:A)-[r:T]->(b) WHERE r.p = 7 RETURN a.p, b.p", "DirectedRelationshipIndexSeek ["},
		{"MATCH (a)-[r:T]->(b) WHERE r.p > 5 AND r.p < 9 RETURN a.p, b.p", "DirectedRelationshipIndexSeekByRange ["},
		{"MATCH (a)-[r:T]->(b:B) WHERE r.p = 1 RETURN a.p, b.p", "DirectedRelationshipIndexSeek ["},
		{"MATCH (a)-[r:T]->(b:B) WHERE r.p >= 20 AND r.p < 30 AND b.p > 2 RETURN a.p", "DirectedRelationshipIndexSeekByRange ["},
		{"MATCH (a)-[r:U]->(c) WHERE a.p > 3 RETURN a.p", "DirectedRelationshipTypeScan ["},
		{"MATCH (a)-[r:T]->(b) WHERE r.p = 3 RETURN count(b.p) AS n", "DirectedRelationshipIndexSeek ["},
	} {
		plan, err := eng.Explain(tc.q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, tc.op) || strings.Contains(plan, "columnarExpand") {
			t.Errorf("%s: plan does not read the relationship index (%s):\n%s", tc.q, tc.op, plan)
		}
		if got, want := riRows(t, eng, tc.q), riRows(t, plain, tc.q); !slices.Equal(got, want) {
			t.Errorf("%s: rows %v, want %v", tc.q, got, want)
		}
	}
}
