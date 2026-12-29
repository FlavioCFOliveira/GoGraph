package expr_test

import (
	"slices"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// labels4131 is a resolver that tests one label at a time.
type labels4131 []string

func (labels4131) NodeProperty(uint64, string) (expr.Value, bool) { return nil, false }

func (l labels4131) HasNodeLabel(_ uint64, label string) bool { return slices.Contains(l, label) }

// listLabels4131 also tests a list of labels at once, and counts the reads.
type listLabels4131 struct {
	labels4131
	reads *int
}

func (l listLabels4131) HasNodeLabel(id uint64, label string) bool {
	*l.reads++
	return l.labels4131.HasNodeLabel(id, label)
}

func (l listLabels4131) HasNodeLabels(_ uint64, labels []string) bool {
	*l.reads++
	return !slices.ContainsFunc(labels, func(s string) bool { return !slices.Contains(l.labels4131, s) })
}

// TestLabelLists_4131: n:L1:L2:… over every form of a node agrees with a scan, for short and long
// lists, repeated and missing labels included.
func TestLabelLists_4131(t *testing.T) {
	r := testfw.Begin(t).Rand()
	verdicts := map[bool]int{}
	for range 300 {
		have := make([]string, r.IntN(40))
		for i := range have {
			have[i] = "L" + strconv.Itoa(i)
		}
		var want []string
		for range 1 + r.IntN(60) {
			if len(have) > 0 && r.IntN(80) > 0 {
				want = append(want, testfw.Pick(r, have))
			} else {
				want = append(want, "Missing")
			}
		}
		truth := !slices.ContainsFunc(want, func(s string) bool { return !slices.Contains(have, s) })
		verdicts[truth]++
		reads := 0
		for name, node := range map[string]expr.Value{
			"node":      expr.NodeValue{ID: 1, Labels: have},
			"lazy":      expr.NewLazyNodeValue(1, labels4131(have)),
			"lazy list": expr.NewLazyNodeValue(1, listLabels4131{have, &reads}),
		} {
			got, err := expr.Eval(&ast.LabelPredicate{Receiver: varExpr("n"), Labels: want}, expr.RowContextOf(map[string]expr.Value{"n": node}), nil, nil)
			if err != nil || got != expr.BoolValue(truth) {
				t.Errorf("%s with %v tested for %v: %v, error %v, want %v", name, have, want, got, err, truth)
			}
		}
		if reads != 1 {
			t.Errorf("%d reads for %d labels, want 1", reads, len(want))
		}
	}
	if verdicts[true] < 20 || verdicts[false] < 20 {
		t.Errorf("verdicts %v: one is hardly tested", verdicts)
	}
}
