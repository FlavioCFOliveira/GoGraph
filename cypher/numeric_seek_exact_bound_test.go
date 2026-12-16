package cypher

// numeric_seek_exact_bound_test.go — sprint 382, task 3532 (FINDING 5831 item 1).
//
// The numeric range predicate rounded every operand to float64 before handing
// it to the paged index. The paged index compares under exact openCypher
// ordering, so the bound 9007199254740993 became 9007199254740992.0 and the
// seek excluded the very integer it was written as. The node path is covered
// by TestNumericEqualitySeek_*; this file covers the relationship equality
// seek, which made the same conversion, and the planner's point-equality
// recognition, which compared float64 images.

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestRelIndexSeek_IntegerAbove2Pow53IsExact: a relationship equality seek of
// an integer above 2^53 returns exactly the relationship carrying it, as the
// scan does, and a closed range whose ends share one float64 image is not
// planned as an equality seek of one of them.
func TestRelIndexSeek_IntegerAbove2Pow53IsExact(t *testing.T) {
	t.Parallel()
	build := func(withIndex bool) *Engine {
		eng := NewEngine(lpgtest.StringFloat64(t))
		riMust(t, eng, "UNWIND range(1, 2000) AS i CREATE (:N)-[:T {w: i, tag: 'i' + toString(i)}]->(:N)")
		riMust(t, eng, `CREATE (:N)-[:T {w: 9007199254740992, tag: 'p53'}]->(:N),
		                      (:N)-[:T {w: 9007199254740993, tag: 'p53plus1'}]->(:N),
		                      (:N)-[:T {w: 9007199254740994, tag: 'p53plus2'}]->(:N)`)
		if withIndex {
			riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
		}
		return eng
	}
	indexed, plain := build(true), build(false)

	for _, tc := range []struct {
		query string
		plan  string
		want  []string
	}{
		{"MATCH (a)-[r:T]->(b) WHERE r.w = 9007199254740993 RETURN r.tag",
			"DirectedRelationshipIndexSeek [", []string{`"p53plus1"|`}},
		{"MATCH (a)-[r:T]->(b) WHERE r.w = 9007199254740992 RETURN r.tag",
			"DirectedRelationshipIndexSeek [", []string{`"p53"|`}},
		{"MATCH (a)-[r:T]->(b) WHERE r.w >= 9007199254740992 AND r.w <= 9007199254740993 RETURN r.tag",
			"DirectedRelationshipIndexSeekByRange [", []string{`"p53"|`, `"p53plus1"|`}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			plan, err := indexed.Explain(tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, tc.plan) {
				t.Fatalf("plan does not name %s, so the seek is not under test:\n%s", tc.plan, plan)
			}
			got, scan := riRows(t, indexed, tc.query), riRows(t, plain, tc.query)
			if !slices.Equal(got, scan) || !slices.Equal(got, tc.want) {
				t.Fatalf("index arm %v, scan arm %v, want %v", got, scan, tc.want)
			}
		})
	}
}
