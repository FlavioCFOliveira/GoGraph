package cypher

// typed_filter_hint_3346_test.go — portal-base Q027 through the typed chunk
// filter (rmp #3346), against a reference that no typed leaf applies to.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// wideContracts builds n :Contract nodes of one key set of twelve keys (wide
// bags), with year and price varying, and returns their ids.
func wideContracts(t *testing.T, n int) (*lpg.Graph[string, float64], *Engine, []graph.NodeID) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	mustRun(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS j CREATE (:Contract {price: toFloat(j * 997 %% 2000), year: 2010 + j %% 4, "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})", n))
	var ids []graph.NodeID
	lpgtest.Project(t, g).Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	return g, eng, ids
}

// TestQ027Shape_MatchesReference runs portal-base Q027 through the columnar
// filter and compares it with the same filter written so that no typed leaf
// applies, over prices of two kinds, missing prices and a missing year.
func TestQ027Shape_MatchesReference(t *testing.T) {
	t.Parallel()
	_, eng, _ := wideContracts(t, 300)
	mustRun(t, eng, "UNWIND range(1, 20) AS j CREATE (:Contract {price: j * 100, year: 2011, "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})")
	mustRun(t, eng, "UNWIND range(1, 20) AS j CREATE (:Contract {year: 2011, f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8})")
	mustRun(t, eng, "UNWIND range(1, 20) AS j CREATE (:Contract {price: toFloat(j * 50), f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8})")
	for _, year := range []int{2010, 2011, 2013} {
		for _, band := range [][2]float64{{0, 500}, {500, 1500}, {1500, 1e12}} {
			q := fmt.Sprintf("MATCH (c:Contract) WHERE c.price >= %v AND c.price < %v AND c.year = %d RETURN count(c) AS n, sum(c.price) AS s", band[0], band[1], year)
			ref := fmt.Sprintf("MATCH (c:Contract) WITH c, c.price AS p, c.year AS y WHERE p >= %v AND p < %v AND y = %d RETURN count(c) AS n, sum(c.price) AS s", band[0], band[1], year)
			got, want := runRows(t, eng, q), runRows(t, eng, ref)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %v, reference %v", q, got, want)
			}
		}
	}
}
