package cypher

// rel_disjoint_plan.go — building the relationship uniqueness an [ir.Apply]
// carries between its arms (rmp #3778).

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// applyRelDisjoint wraps op, the join built for ap over the combined row schema
// describes, in the check of ap.Disjoint. It returns op unchanged when ap carries
// none, so a MATCH with a single relationship path pays nothing. A name the row
// does not hold is an error: skipping it would return rows the pattern excludes.
func applyRelDisjoint(op exec.Operator, ap *ir.Apply, schema map[string]int, bopts *buildOpts) (exec.Operator, error) {
	if ap.Disjoint == nil {
		return op, nil
	}
	outer, err := relColumns(ap.Disjoint.Outer, schema)
	if err != nil {
		return nil, err
	}
	inner, err := relColumns(ap.Disjoint.Inner, schema)
	if err != nil {
		return nil, err
	}
	return exec.NewRelUniquenessFilter(profileIntermediate(bopts, op), outer, inner), nil
}

// relColumns resolves relationship variables to their row columns.
func relColumns(names []string, schema map[string]int) ([]int, error) {
	cols := make([]int, len(names))
	for i, n := range names {
		c, ok := schema[n]
		if !ok {
			return nil, fmt.Errorf("cypher: relationship variable %q of a uniqueness check is not in the row", n)
		}
		cols[i] = c
	}
	return cols, nil
}
