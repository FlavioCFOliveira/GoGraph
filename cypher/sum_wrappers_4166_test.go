package cypher

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/exactsum"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSumWrappers_4166: each aggregator that wraps another one passes on the error that the
// inner one has after its last Step. One that does not would turn an overflow into null.
func TestSumWrappers_4166(t *testing.T) {
	testfw.Begin(t)
	for name, wrap := range map[string]func(funcs.Aggregator) funcs.Aggregator{
		"distinct": func(a funcs.Aggregator) funcs.Aggregator { return newDistinctAggregator(a, 0) },
		"memory":   func(a funcs.Aggregator) funcs.Aggregator { return &memAggregator{Aggregator: a} },
		"both": func(a funcs.Aggregator) funcs.Aggregator {
			return newDistinctAggregator(&memAggregator{Aggregator: a}, 0)
		},
	} {
		a := wrap(exactsum.New())
		a.Init()
		for _, v := range []expr.Value{max4166, expr.IntegerValue(1)} {
			mustNoErr(t, a.Step(v))
		}
		if exactsum.Err(a) == nil {
			t.Errorf("%s: the overflow is lost", name)
		}
		mustNoErr(t, a.Step(expr.IntegerValue(-5)))
		if err := exactsum.Err(a); err != nil {
			t.Errorf("%s: %v for a total that fits", name, err)
		}
	}
}
