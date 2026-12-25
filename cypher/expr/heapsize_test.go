//go:build !race

package expr

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// heapKinds makes the value number i of each kind, sharing nothing between two values. The
// race detector changes the sizes of objects, so the file is built without it only.
var heapKinds = map[string]func(i int) Value{
	"null":          func(int) Value { return Null },
	"Boolean":       func(i int) Value { return BoolValue(i%2 == 0) },
	"small integer": func(i int) Value { return IntegerValue(i % 256) },
	"integer":       func(i int) Value { return IntegerValue(i + 256) },
	"float":         func(i int) Value { return FloatValue(float64(i) + 0.5) },
	"empty string":  func(int) Value { return StringValue("") },
	"short string":  func(i int) Value { return StringValue(fmt.Sprintf("%06d", i)) },
	"string":        func(i int) Value { return StringValue(fmt.Sprintf("%0100d", i)) },
	"long string":   func(i int) Value { return StringValue(fmt.Sprintf("%03000d", i)) },
	"date":          func(i int) Value { return NewDate(2000, 1, i) },
	"local time":    func(i int) Value { return LocalTimeValue{Nanos: int64(i)} },
	"time":          func(i int) Value { return TimeValue{Nanos: int64(i), OffsetSec: 3600} },
	"local datetime": func(i int) Value {
		return NewLocalDateTime(2000, 1, i, 0, 0, 0, 0)
	},
	"datetime": func(i int) Value { return NewDateTime(2000, 1, i, 0, 0, 0, 0, time.UTC) },
	"datetime at an offset": func(i int) Value {
		return NewDateTime(2000, 1, i, 0, 0, 0, 0, offsetLocation(3600))
	},
	"datetime in a zone": func(i int) Value {
		v, err := ParseDateTime(fmt.Sprintf("%04d-01-01T00:00[Europe/Lisbon]", 1000+i%9000))
		if err != nil {
			panic(err)
		}
		return v
	},
	"duration":             func(i int) Value { return NewDuration(0, int64(i), 0, 0) },
	"point":                func(i int) Value { return PointValue{SRID: 7203, X: float64(i)} },
	"empty list":           func(int) Value { return ListValue{} },
	"list of 1":            func(i int) Value { return ListValue{IntegerValue(i + 256)} },
	"list of 4":            heapList(4),
	"list of 100":          heapList(100),
	"empty map":            func(int) Value { return MapValue{} },
	"map of 1":             heapMap(1),
	"map of 8":             heapMap(8),
	"map of 9":             heapMap(9),
	"map of 14":            heapMap(14),
	"map of 15":            heapMap(15),
	"map of 100":           heapMap(100),
	"map of 1000":          heapMap(1000),
	"map in a map":         func(i int) Value { return MapValue{"a": MapValue{"a": MapValue{"a": IntegerValue(i + 256)}}} },
	"list in a list":       func(i int) Value { return ListValue{ListValue{ListValue{IntegerValue(i + 256)}}} },
	"list of maps":         func(i int) Value { return ListValue{heapMap(1)(i), heapMap(2)(i)} },
	"node":                 func(i int) Value { return heapNode(i) },
	"node without":         func(i int) Value { return NodeValue{ID: uint64(i)} },
	"relationship":         func(i int) Value { return heapRel(i) },
	"relationship without": func(i int) Value { return RelationshipValue{ID: uint64(i), Type: "R"} },
	"path": func(i int) Value {
		return PathValue{Nodes: []NodeValue{heapNode(i), heapNode(i), heapNode(i)}, Relationships: []RelationshipValue{heapRel(i), heapRel(i)}}
	},
	"lazy node":         func(i int) Value { return NewLazyNodeValue(uint64(i), nil) },
	"lazy relationship": func(i int) Value { return NewLazyRelationshipValue(uint64(i), "R", RelSource{}, nil) },
}

func heapList(n int) func(int) Value {
	return func(i int) Value {
		l := make(ListValue, n)
		for j := range l {
			l[j] = IntegerValue(i + 256)
		}
		return l
	}
}

func heapMap(n int) func(int) Value {
	keys := make([]string, n)
	for j := range keys {
		keys[j] = fmt.Sprint("k", j)
	}
	return func(i int) Value {
		m := make(MapValue, n)
		for _, k := range keys {
			m[k] = IntegerValue(i + 256)
		}
		return m
	}
}

func heapNode(i int) NodeValue {
	return NodeValue{ID: uint64(i), Labels: []string{"A"}, Properties: MapValue{"v": IntegerValue(i + 256)}}
}

func heapRel(i int) RelationshipValue {
	return RelationshipValue{ID: uint64(i), Type: "R", Properties: MapValue{"v": IntegerValue(i + 256)}}
}

// liveHeap is the live heap after what is dead was swept.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// heapRatio returns size over the growth of the heap, with the values build made alive.
func heapRatio(size func(ListValue) int64, build func() ListValue) (ratio float64, live int64) {
	base := liveHeap()
	l := build()
	live = liveHeap() - base
	n := size(l)
	runtime.KeepAlive(l)
	return float64(n) / float64(live), live
}

// TestHeapSize compares [HeapSize] with the live heap for every kind of value.
func TestHeapSize(t *testing.T) {
	testfw.Begin(t)
	for name, value := range heapKinds {
		n := 20_000
		if strings.HasSuffix(name, "00") || name == "long string" {
			n = 2_000
		}
		value(0) // loads a zone
		ratio, live := heapRatio(func(l ListValue) int64 { return HeapSize(l) }, func() ListValue {
			l := make(ListValue, n)
			for i := range l {
				l[i] = value(i)
			}
			return l
		})
		t.Logf("%-22s %6d B each, ratio %.2f", name, live/int64(n), ratio)
		if ratio < 0.8 || ratio > 1.25 {
			t.Errorf("%s: %.2f of the live heap", name, ratio)
		}
	}
}

// TestEvaluationHeldAgainstHeap compares what an evaluation records for the list it returns
// with the live heap, for what a comprehension can make of a row.
func TestEvaluationHeldAgainstHeap(t *testing.T) {
	testfw.Begin(t)
	x := &ast.Variable{Name: "x"}
	one := &ast.IntLiteral{Value: 1}
	lit := func(e ...ast.Expression) ast.Expression { return &ast.ListLiteral{Elements: e} }
	obj := func(k string, e ast.Expression) ast.Expression {
		return &ast.MapLiteral{Keys: []string{k}, Values: []ast.Expression{e}}
	}
	xs := make(ListValue, 20_000)
	for i := range xs {
		xs[i] = IntegerValue(i + 256)
	}
	for name, e := range map[string]ast.Expression{
		"integer":        &ast.BinaryOp{Left: x, Operator: "+", Right: one},
		"string":         &ast.BinaryOp{Left: &ast.StringLiteral{Value: "abcdefgh"}, Operator: "+", Right: x},
		"list":           lit(x),
		"longer list":    lit(x, x, x, x, x, x, x, x),
		"list in a list": lit(lit(lit(x))),
		"slice":          &ast.SliceExpr{Expr: lit(x, x, x, x, x, x, x, x), To: &ast.IntLiteral{Value: 7}},
		"map":            obj("a", x),
		"map in a map":   obj("a", obj("a", obj("a", x))),
		"projection":     &ast.MapProjection{Subject: &ast.Variable{Name: "m"}, Items: []*ast.MapProjectionItem{{IsAll: true}, {Key: "x", Value: x}}},
		"filtered":       &ast.ListComprehension{Variable: "y", Source: &ast.Variable{Name: "ys"}, Predicate: &ast.BinaryOp{Left: &ast.Variable{Name: "y"}, Operator: "=", Right: x}},
		"doubled": &ast.ReduceExpr{AccVar: "acc", Init: lit(), ElemVar: "y", Source: lit(x, x, x), Projection: &ast.BinaryOp{
			Left: &ast.Variable{Name: "acc"}, Operator: "+", Right: lit(lit(x))}},
	} {
		st := &evalCallState{budget: evalBudget{remaining: DefaultMaxListElements, bytesRemaining: DefaultMaxStringEvalBytes}, work: Work{ctx: t.Context()}}
		row := NewRowContext(NewRowLayout([]string{"xs", "ys", "m"}), []Value{xs, xs[:100], heapMap(9)(1)})
		comp := &ast.ListComprehension{Variable: "x", Source: &ast.Variable{Name: "xs"}, Projection: e}
		ratio, live := heapRatio(func(ListValue) int64 { return st.holding() }, func() ListValue {
			v, err := evalExpr(comp, row, st, nil, nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return v.(ListValue)
		})
		t.Logf("%-16s %6d B each, ratio %.2f", name, live/int64(len(xs)), ratio)
		// The integer x of the row counts again in each list or map that holds it.
		if ratio < 0.8 || ratio > 1.5 {
			t.Errorf("%s: %.2f of the live heap", name, ratio)
		}
	}
}
