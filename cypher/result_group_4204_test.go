package cypher

// result_group_4204_test.go — a small materialised result has no finalizer of its own, and what
// dropped results hold still comes back (rmp #4204).
//
// Layer: short. The tests are not parallel: they count finalizers of the whole process.

import (
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSmallResultHasNoFinalizer_4204: the runtime ends the process when a second finalizer is
// set on an object, so that this one can be set proves that there was none.
func TestSmallResultHasNoFinalizer_4204(t *testing.T) {
	testfw.Begin(t)
	e := newTinyEngine(t)
	for _, q := range []string{"RETURN 1", "MATCH (n) RETURN n", "MATCH (n) RETURN n.x"} {
		res, err := e.Run(t.Context(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		runtime.SetFinalizer(res, func(*Result) {})
		runtime.SetFinalizer(res, nil)
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDroppedResultsGiveBack_4204 drops results without Close: each is counted, and the memory
// of the engine comes back in full, for small results and for large ones.
func TestDroppedResultsGiveBack_4204(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{GlobalMaxResultBytes: 1 << 30})
	p := withLeakProbe(t, func() {})
	drainFinalizers(t, p)
	before := p.leaked.Load()
	const small, large = 10_000, 5
	func() {
		for i := range small {
			res, err := e.Run(t.Context(), "RETURN $x AS x", map[string]expr.Value{"x": expr.StringValue("some text")})
			if err != nil {
				t.Fatal(err)
			}
			if i%4 == 0 { // the others of its group are dropped
				if err := res.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
		for range large {
			res, err := e.Run(t.Context(), "UNWIND range(1, 10000) AS i RETURN i", nil)
			if err != nil {
				t.Fatal(err)
			}
			if !res.finalized {
				t.Fatal("a large result has no finalizer of its own")
			}
		}
		if e.globalMem.used.Load() <= 0 {
			t.Fatal("the results hold nothing: the test proves nothing")
		}
	}()
	drainFinalizers(t, p)
	if got := e.globalMem.used.Load(); got != 0 {
		t.Errorf("%d bytes of dropped results are still charged", got)
	}
	if got, want := p.leaked.Load()-before, uint64(small-small/4+large); got != want {
		t.Errorf("%d dropped results were counted, want %d", got, want)
	}
}

// TestGroupShare_4204: one open result can hold back the shares of the others of its group, so
// a group takes only shares that are small beside the budget.
func TestGroupShare_4204(t *testing.T) {
	testfw.Begin(t)
	const budget = 1 << 20
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{GlobalMaxResultBytes: budget})
	for _, tc := range []struct {
		text  int
		group bool
	}{{100, true}, {budget / resultGroupPart * 2, false}} {
		text := map[string]expr.Value{"x": expr.StringValue(make([]byte, tc.text))}
		res, err := e.Run(t.Context(), "RETURN $x AS x", text)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.group != nil; got != tc.group || res.finalized == got {
			t.Errorf("a share of %d bytes: in a group %v, a finalizer of its own %v", res.globalCharged, got, res.finalized)
		}
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if held := int64(resultGroupSize-1) * groupShare(e.globalMem); held > budget/16 {
		t.Errorf("one result can hold back %d bytes of %d", held, budget)
	}
	if got := groupShare(nil); got != resultGroupShare {
		t.Errorf("without a budget a share may be %d", got)
	}
	if used := e.globalMem.used.Load(); used != 0 {
		t.Errorf("%d bytes are still charged", used)
	}
}
