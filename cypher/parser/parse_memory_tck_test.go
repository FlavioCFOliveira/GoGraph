package parser_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// TestParseMemoryEstimateOfStatements measures statements of the TCK and generated ones
// against their estimate. Each is parsed eight times, because one of them holds little
// more than the measurement errs by.
func TestParseMemoryEstimateOfStatements(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	scenarios, err := tck.LoadScenarios()
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	first, every := r.IntN(32), 32
	if testfw.Layer() == testfw.Nightly {
		first, every = 0, 1
	}
	for i := first; i < len(scenarios); i += every {
		texts = append(texts, scenarios[i].Query)
	}
	for range testfw.AtLeast(r, 40) {
		q, _ := cyphergen.Gen(r, cyphergen.Schema{}, cyphergen.Full)
		texts = append(texts, q)
	}
	var held, estimate int64
	for _, q := range texts {
		h, e := parser.HeldByParse(t, q, 8)
		if h > e {
			t.Errorf("%s\nholds %d bytes, estimated %d", q, h, e)
		}
		held, estimate = held+h, estimate+e
	}
	t.Logf("%d statements hold %d bytes, estimated %d (%.2f)", len(texts), held, estimate, float64(estimate)/float64(held))
}
