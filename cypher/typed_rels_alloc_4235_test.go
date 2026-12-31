//go:build !race && !gograph_invariants

package cypher

// typed_rels_alloc_4235_test.go — what a relationship costs that a filter rejects. The race build
// is left out, where a sync.Pool drops one of four cursors, and that with invariants, which uses
// none again.
//
// Layer: short.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTypedRelsAllocateNothing_4235 measures the objects that a statement allocates for each
// relationship that a filter rejects: none, whatever number of properties the relationship has.
func TestTypedRelsAllocateNothing_4235(t *testing.T) {
	testfw.Begin(t)
	const few, many = 200, 1800
	var engines [2]*Engine
	for i, n := range []int{few, many} {
		engines[i] = NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
		for _, q := range []string{
			"CREATE (:Hub)",
			fmt.Sprintf("MATCH (h:Hub) UNWIND range(1, %d) AS i CREATE (h)-[:R {a: i, b: 'text ' + i}]->(:N)", n),
		} {
			if _, err := rows4171(t.Context(), engines[i], q); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, q := range []string{
		"MATCH (:Hub)-[r:R]->(n) WHERE r.a = -1 RETURN n",
		"MATCH (:Hub)-[r:R]->(n) WHERE r.b = 'x' AND r.a IN [-1, -2] RETURN n",
		"MATCH (:Hub)-[r:R]->(n) WHERE r.nosuchkey = 1 OR r.b STARTS WITH 'x' RETURN n",
	} {
		var allocs [2]float64
		for i, e := range engines {
			allocs[i] = testing.AllocsPerRun(20, func() {
				if rows, err := rows4171(t.Context(), e, q); err != nil || len(rows) != 0 {
					t.Fatalf("%s: %d rows (%v)", q, len(rows), err)
				}
			})
		}
		// Ids are boxed in blocks.
		if perRow := (allocs[1] - allocs[0]) / (many - few); perRow > 0.1 {
			t.Errorf("%s: %.2f objects for each rejected row (%v)", q, perRow, allocs)
		}
	}
}
