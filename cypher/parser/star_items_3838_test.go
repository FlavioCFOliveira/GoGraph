package parser_test

// star_items_3838_test.go — rmp #3838: the items after a `*` are part of the
// projection, and of its text.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestItemsAfterStar_3838(t *testing.T) {
	testfw.Begin(t)
	for q, want := range map[string]string{
		"MATCH (n) RETURN *":                            "*",
		"MATCH (n) RETURN *, 1 AS y":                    "*, 1 AS y",
		"MATCH (n) RETURN DISTINCT *, 1 AS y, 2 AS z":   "DISTINCT *, 1 AS y, 2 AS z",
		"MATCH (n) RETURN *, 1 AS y ORDER BY y LIMIT 1": "*, 1 AS y ORDER BY y ASC LIMIT 1",
		"MATCH (n) RETURN * LIMIT 1":                    "* LIMIT 1",
	} {
		tree, err := parser.Parse(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := tree.(*ast.SingleQuery).Return.Projection.String(); got != want { //nolint:forcetypeassert // no UNION above
			t.Errorf("%s: projection %q, want %q", q, got, want)
		}
	}
}
