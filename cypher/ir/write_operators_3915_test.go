package ir

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// writeOperators3915 are the operators that change the graph, each with the fields that
// say what it writes. A FOREACH is not among them: what it writes is in its body.
var writeOperators3915 = []LogicalPlan{
	&CreateNode{NodeVar: "a", Labels: []string{"L"}},
	&CreateRelationship{StartVar: "a", EndVar: "b", RelVar: "r", RelType: "T"},
	&SetProperty{EntityVar: "a", PropertyKey: "k"},
	&SetAllProperties{EntityVar: "a"},
	&SetLabels{NodeVar: "a", Labels: []string{"L"}},
	&RemoveProperty{EntityVar: "a", PropertyKey: "k"},
	&RemoveLabels{NodeVar: "a", Labels: []string{"L"}},
	&DeleteNode{NodeVar: "a"},
	&DeleteRelationship{RelVar: "r"},
	&DetachDelete{NodeVar: "a"},
	&Merge{BoundVars: []string{"a"}},
	&MergeRelationship{SrcVar: "a", DstVar: "b", RelVar: "r", RelType: "T"},
	&MergePattern{},
	&MergeActions{Merge: &Merge{BoundVars: []string{"a"}}},
}

// deleteOperators3915 are the operators of writeOperators3915 that delete an entity.
var deleteOperators3915 = map[string]bool{"DeleteNode": true, "DeleteRelationship": true, "DetachDelete": true}

// readOperators3915 are the operators that do not change the graph.
var readOperators3915 = []LogicalPlan{
	&AllNodesScan{}, &NodeByLabelScan{}, &NodeByIndexSeek{}, &NodeByIndexRangeScan{}, &Argument{},
	&Expand{}, &OptionalExpand{}, &VarLengthExpand{}, &ShortestPath{}, &ProjectEndpoints{}, &NamedPath{},
	&Selection{}, &Projection{}, &EagerAggregation{}, &Sort{}, &Top{}, &Limit{}, &Skip{}, &Distinct{}, &Eager{}, &EntityCheck{},
	&Apply{}, &CorrelatedApply{}, &OptionalApply{}, &SemiApply{}, &AntiSemiApply{}, &RollUpApply{}, &CallSubquery{},
	&SubqueryExists{}, &SubqueryCount{}, &Union{}, &UnionAll{}, &Unwind{}, &ProduceResults{},
	&ProcedureCall{}, // no procedure receives a way to write
	&ShowIndexes{}, &ShowConstraints{},
	// These change the schema, in a statement of their own that has no other clause.
	&CreateIndex{}, &DropIndex{}, &CreateConstraint{}, &DropConstraint{},
}

func operatorName3915(p LogicalPlan) string { return reflect.TypeOf(p).Elem().Name() }

// planTypes3915 returns the operators in the source of this package: the types that
// declare the methods Children and Vars.
func planTypes3915(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]int{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Children" && fn.Name.Name != "Vars" {
				continue
			}
			recv := fn.Recv.List[0].Type
			if star, isPtr := recv.(*ast.StarExpr); isPtr {
				recv = star.X
			}
			if id, isIdent := recv.(*ast.Ident); isIdent {
				methods[id.Name]++
			}
		}
	}
	types := map[string]bool{}
	for name, n := range methods {
		if n == 2 {
			types[name] = true
		}
	}
	if len(types) < 40 {
		t.Fatalf("only %d operators found in the source", len(types))
	}
	return types
}

// ContainsWrite, ContainsDelete and pendingWrites list the operators that write and take
// every other one for a read. An operator that one of them misses would run a statement
// in the wrong order, or as a read, with no error (rmp #3915). So each operator of the
// package is classified here, and each function must answer for it as classified.
func TestWriteOperatorsAreKnown_3915(t *testing.T) {
	testfw.Begin(t)
	classified := map[string]bool{"Foreach": true}
	check := func(p LogicalPlan, writes bool) {
		name := operatorName3915(p)
		if classified[name] {
			t.Errorf("%s is classified twice", name)
		}
		classified[name] = true
		if got := ContainsWrite(p); got != writes {
			t.Errorf("ContainsWrite(%s) = %v, want %v", name, got, writes)
		}
		if got, want := ContainsDelete(p), deleteOperators3915[name]; got != want {
			t.Errorf("ContainsDelete(%s) = %v, want %v", name, got, want)
		}
		for _, spine := range []bool{true, false} {
			var w writeSet
			(&translator{}).pendingWrites(p, spine, &w)
			if got := !w.empty(); got != writes {
				t.Errorf("pendingWrites(%s, spine %v) finds a write: %v, want %v", name, spine, got, writes)
			}
			if deletes := w.deletes || w.all; deleteOperators3915[name] && !deletes {
				t.Errorf("pendingWrites(%s, spine %v) finds no delete", name, spine)
			}
		}
	}
	for _, p := range writeOperators3915 {
		check(p, true)
	}
	for _, p := range readOperators3915 {
		check(p, false)
	}
	types := planTypes3915(t)
	for name := range types {
		if !classified[name] {
			t.Errorf("%s is not classified: add it to writeOperators3915 or readOperators3915, and to ContainsWrite, ContainsDelete and pendingWrites if it writes", name)
		}
	}
	for name := range classified {
		if !types[name] {
			t.Errorf("%s is classified and is no operator of the package", name)
		}
	}
}

// A write in the body of a FOREACH is a write of the statement, and is found wherever it
// stands.
func TestForeachWritesAreKnown_3915(t *testing.T) {
	testfw.Begin(t)
	// The grammar allows updating clauses only in the body, so a FOREACH is a write itself.
	if f := (&Foreach{Outer: &Argument{}, Inner: &Argument{}}); !ContainsWrite(f) || ContainsDelete(f) {
		t.Errorf("FOREACH: ContainsWrite %v, ContainsDelete %v; want true, false", ContainsWrite(f), ContainsDelete(f))
	}
	for _, body := range writeOperators3915 {
		name := operatorName3915(body)
		f := &Foreach{Outer: &Argument{}, Inner: body}
		if !ContainsWrite(f) {
			t.Errorf("ContainsWrite of a FOREACH over %s is false", name)
		}
		if got, want := ContainsDelete(f), deleteOperators3915[name]; got != want {
			t.Errorf("ContainsDelete of a FOREACH over %s = %v, want %v", name, got, want)
		}
		var w writeSet
		(&translator{}).pendingWrites(f, true, &w)
		if w.empty() {
			t.Errorf("pendingWrites of a FOREACH over %s finds no write", name)
		}
	}
}

// A write in the inner arm of an operator runs once for each outer row, so no pipeline
// breaker in the arm completes it, and its names are those of the arm.
func TestInnerArmWritesArePending_3915(t *testing.T) {
	testfw.Begin(t)
	outer, inner := &Argument{}, &Eager{Child: &SetProperty{EntityVar: "a", PropertyKey: "k"}}
	arms := []LogicalPlan{
		&Apply{Outer: outer, Inner: inner}, &CorrelatedApply{Outer: outer, Inner: inner}, &OptionalApply{Outer: outer, Inner: inner},
		&SemiApply{Outer: outer, Inner: inner}, &AntiSemiApply{Outer: outer, Inner: inner}, &RollUpApply{Outer: outer, Inner: inner},
		&CallSubquery{Outer: outer, Inner: inner}, &Foreach{Outer: outer, Inner: inner},
	}
	tested := map[string]bool{}
	for _, p := range arms {
		name := operatorName3915(p)
		tested[name] = true
		var w writeSet
		(&translator{}).pendingWrites(p, true, &w)
		if w.empty() || !w.lost {
			t.Errorf("pendingWrites of a write in the inner arm of %s: found %v, names lost %v; want true, true", name, !w.empty(), w.lost)
		}
	}
	// Every operator with a field Inner beside a field Outer has such an arm.
	for _, p := range append([]LogicalPlan{&Foreach{}}, readOperators3915...) {
		typ := reflect.TypeOf(p).Elem()
		_, hasOuter := typ.FieldByName("Outer")
		_, hasInner := typ.FieldByName("Inner")
		if hasOuter && hasInner && !tested[typ.Name()] {
			t.Errorf("%s has an inner arm and is not tested", typ.Name())
		}
	}
}
