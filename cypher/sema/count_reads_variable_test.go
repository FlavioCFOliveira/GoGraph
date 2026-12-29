package sema_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCountThatReadsAVariable: the error of a SKIP or LIMIT that reads a variable says so. It spoke
// of Boolean operands (rmp #4001).
func TestCountThatReadsAVariable(t *testing.T) {
	testfw.Begin(t)
	for clause, query := range map[string]string{
		"SKIP":  "UNWIND [1, 2] AS v RETURN v SKIP v",
		"LIMIT": "UNWIND [1, 2] AS v WITH v LIMIT v + 1 RETURN v",
	} {
		q, err := parser.Parse(query)
		if err != nil {
			t.Fatal(err)
		}
		errs := sema.Analyse(q)
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), clause+" is evaluated once") {
			t.Errorf("%s: %v", query, errs)
		}
	}
}
