//go:build !race

package exec

// heap_4123_test.go — what a breaker charges for the rows it keeps, against the live heap,
// for every kind of value (rmp #4123). The race detector changes the sizes of objects. Not
// parallel: it reads the live heap.

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// kindSource emits n rows of an integer and a fresh value.
type kindSource struct {
	genSource
	value func(i int) expr.Value
}

func (s *kindSource) Next(out *Row) (bool, error) {
	if s.i >= s.n {
		return false, nil
	}
	*out = Row{expr.IntegerValue(s.i + 1000), s.value(s.i)}
	s.i++
	return true, nil
}

func TestBreakersAgainstHeap(t *testing.T) {
	testfw.Begin(t)
	const rows = 20_000
	entry := func(i int) expr.MapValue { return expr.MapValue{"a": expr.IntegerValue(i + 1000)} }
	node := func(i int) expr.NodeValue {
		return expr.NodeValue{ID: uint64(i), Labels: []string{"A"}, Properties: entry(i)}
	}
	kinds := map[string]func(i int) expr.Value{
		"integer":  func(i int) expr.Value { return expr.IntegerValue(i + 1000) },
		"string":   func(i int) expr.Value { return expr.StringValue(fmt.Sprintf("%040d", i)) },
		"date":     func(i int) expr.Value { return expr.NewDate(2000, 1, i) },
		"point":    func(i int) expr.Value { return expr.PointValue{SRID: 7203, X: float64(i)} },
		"list":     func(i int) expr.Value { return expr.ListValue{expr.IntegerValue(3*i + 1000), expr.Null} },
		"map":      func(i int) expr.Value { return entry(i) },
		"deep map": func(i int) expr.Value { return expr.MapValue{"a": entry(i), "b": expr.ListValue{entry(i)}} },
		"node":     func(i int) expr.Value { return node(i) },
		"path": func(i int) expr.Value {
			return expr.PathValue{Nodes: []expr.NodeValue{node(i), node(i + 1)}, Relationships: []expr.RelationshipValue{{ID: uint64(i), Type: "R"}}}
		},
	}
	keyCol := func(r Row) (expr.Value, error) { return r[0], nil }
	estimate := func(r Row) (n int64) {
		for _, v := range r {
			n += expr.HeapSize(v)
		}
		return n
	}
	breakers := map[string]func(child Operator) (Operator, *byteBudget){
		"Sort": func(child Operator) (Operator, *byteBudget) {
			op, err := NewSort(child, []SortKey{{ColIdx: 0}}, 0)
			if err != nil {
				t.Fatal(err)
			}
			return op.WithByteBudget(0, estimate), &op.budget
		},
		"Top": func(child Operator) (Operator, *byteBudget) {
			op, err := NewTop(child, []SortKey{{ColIdx: 0}}, rows, 0)
			if err != nil {
				t.Fatal(err)
			}
			return op.WithByteBudget(0, estimate), &op.budget
		},
		"Eager": func(child Operator) (Operator, *byteBudget) {
			op := NewEager(child, 0).WithByteBudget(0, estimate)
			return op, &op.budget
		},
		"Distinct": func(child Operator) (Operator, *byteBudget) {
			op := NewDistinct(child, 0).WithByteBudget(0, estimate)
			return op, &op.budget
		},
		"HashJoin": func(child Operator) (Operator, *byteBudget) {
			op := NewHashJoin(child, &sliceSource{}, keyCol, keyCol, true).WithByteBudget(0, estimate)
			return op, &op.budget
		},
		"EagerAggregation": func(child Operator) (Operator, *byteBudget) {
			op, err := NewEagerAggregation(child, []int{0, 1}, []funcs.AggregatorFactory{funcs.NewCountStarAgg()}, 0)
			if err != nil {
				t.Fatal(err)
			}
			op.WithByteBudget(0, estimate)
			return op, &op.budget
		},
	}
	for name, breaker := range breakers {
		for kind, value := range kinds {
			ctx, _ := trackedContext(t)
			op, budget := breaker(&kindSource{genSource{n: rows}, value})
			base := liveHeap()
			mustInit(ctx, t, op)
			var row Row
			for i := 0; name == "Distinct" || i == 0; i++ { // Distinct emits what it keeps
				ok, err := op.Next(&row)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
			}
			live := liveHeap() - base
			charged := budget.mem.Used()
			runtime.KeepAlive(op)
			ratio := float64(charged) / float64(live)
			t.Logf("%-16s %-8s %5d B a row, ratio %.2f", name, kind, live/rows, ratio)
			if ratio < 0.8 || ratio > 1.5 {
				t.Errorf("%s of %s: charged %.2f of the live heap", name, kind, ratio)
			}
			if err := op.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}
