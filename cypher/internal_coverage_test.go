package cypher

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ─────────────────────────────────────────────────────────────────────────────
// BuildPlan — direct access to unexported walker/labelSrc types
// ─────────────────────────────────────────────────────────────────────────────

func TestBuildPlan_AllNodesScan(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	if err := g.AddNode("A"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	if err := g.AddNode("B"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}

	walker := &lpgNodeWalker{g: portBView(t, g)}
	labelSrc := &lpgLabelResolver{g: portBView(t, g)}

	scan := ir.NewAllNodesScan("n")
	plan := ir.NewProduceResults([]string{"n"}, scan)

	op, cols, err := BuildPlan(plan, walker, labelSrc, funcs.DefaultRegistry, nil)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if len(cols) != 1 || cols[0] != "n" {
		t.Errorf("unexpected cols: %v", cols)
	}

	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("op.Init: %v", err)
	}
	defer op.Close()

	count := 0
	var row exec.Row
	for {
		ok, err := op.Next(&row)
		if err != nil {
			t.Fatalf("op.Next: %v", err)
		}
		if !ok {
			break
		}
		count++
	}
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}
}

func TestBuildPlan_NonProduceResultsRoot(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	walker := &lpgNodeWalker{g: portBView(t, g)}
	labelSrc := &lpgLabelResolver{g: portBView(t, g)}

	scan := ir.NewAllNodesScan("n")
	_, _, err := BuildPlan(scan, walker, labelSrc, funcs.DefaultRegistry, nil)
	if err == nil {
		t.Fatal("expected error for non-ProduceResults root")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// BuildPlanWithMutator
// ─────────────────────────────────────────────────────────────────────────────

func TestBuildPlanWithMutator_AllNodesScan(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	if err := g.AddNode("X"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}

	walker := &lpgNodeWalker{g: portBView(t, g)}
	labelSrc := &lpgLabelResolver{g: portBView(t, g)}

	scan := ir.NewAllNodesScan("n")
	plan := ir.NewProduceResults([]string{"n"}, scan)

	op, cols, err := BuildPlanWithMutator(plan, walker, labelSrc, funcs.DefaultRegistry, nil, nil)
	if err != nil {
		t.Fatalf("BuildPlanWithMutator: %v", err)
	}
	if len(cols) != 1 || cols[0] != "n" {
		t.Errorf("unexpected cols: %v", cols)
	}

	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("op.Init: %v", err)
	}
	defer op.Close()

	var row exec.Row
	for {
		ok, err := op.Next(&row)
		if err != nil {
			t.Fatalf("op.Next: %v", err)
		}
		if !ok {
			break
		}
	}
}

func TestBuildPlanWithMutator_WriteOnlyRoot(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	walker := &lpgNodeWalker{g: portBView(t, g)}
	labelSrc := &lpgLabelResolver{g: portBView(t, g)}

	// A write-only plan (no ProduceResults wrapper) — exercises the
	// non-ProduceResults branch in BuildPlanWithMutator.
	scan := ir.NewAllNodesScan("n")
	op, _, err := BuildPlanWithMutator(scan, walker, labelSrc, funcs.DefaultRegistry, nil, nil)
	if err != nil {
		t.Fatalf("BuildPlanWithMutator (write-only): %v", err)
	}
	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("op.Init: %v", err)
	}
	if err := op.Close(); err != nil {
		t.Fatalf("op.Close: %v", err)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// astLiteralToValue — all literal branches + parameter (bound/unbound)
// ─────────────────────────────────────────────────────────────────────────────

func TestAstLiteralToValue_AllBranches(t *testing.T) {
	t.Parallel()
	params := map[string]expr.Value{
		"x": expr.StringValue("hello"),
	}

	cases := []struct {
		name    string
		node    ast.Expression
		wantErr bool
		wantVal expr.Value
	}{
		{
			name:    "string literal",
			node:    &ast.StringLiteral{Value: "world"},
			wantVal: expr.StringValue("world"),
		},
		{
			name:    "int literal",
			node:    &ast.IntLiteral{Value: 42},
			wantVal: expr.IntegerValue(42),
		},
		{
			name:    "float literal",
			node:    &ast.FloatLiteral{Value: 3.14},
			wantVal: expr.FloatValue(3.14),
		},
		{
			name:    "bool literal true",
			node:    &ast.BoolLiteral{Value: true},
			wantVal: expr.BoolValue(true),
		},
		{
			name:    "bool literal false",
			node:    &ast.BoolLiteral{Value: false},
			wantVal: expr.BoolValue(false),
		},
		{
			name:    "param bound",
			node:    &ast.Parameter{Name: "x"},
			wantVal: expr.StringValue("hello"),
		},
		{
			name:    "param unbound",
			node:    &ast.Parameter{Name: "missing"},
			wantVal: expr.Null,
		},
		{
			name:    "unsupported node type",
			node:    &ast.Variable{Name: "n"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := astLiteralToValue(tc.node, params)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantVal {
				t.Errorf("got %v, want %v", got, tc.wantVal)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// extractEqFromAST — all paths: left=Property, right=Property (mirror),
// non-BinaryOp, wrong operator, non-property sides
// ─────────────────────────────────────────────────────────────────────────────

func TestExtractEqFromAST_AllBranches(t *testing.T) {
	t.Parallel()

	varN := &ast.Variable{Name: "n"}
	prop := &ast.Property{Receiver: varN, Key: "name"}

	t.Run("left=Property right=literal", func(t *testing.T) {
		binOp := &ast.BinaryOp{
			Left:     prop,
			Operator: "=",
			Right:    &ast.StringLiteral{Value: "Alice"},
		}
		key, val, ok := extractEqFromAST(binOp, "n", nil)
		if !ok {
			t.Fatal("expected ok=true")
		}
		if key != "name" {
			t.Errorf("key = %q, want %q", key, "name")
		}
		if val != expr.StringValue("Alice") {
			t.Errorf("val = %v, want StringValue(Alice)", val)
		}
	})

	t.Run("mirror form: right=Property left=literal", func(t *testing.T) {
		binOp := &ast.BinaryOp{
			Left:     &ast.StringLiteral{Value: "Bob"},
			Operator: "=",
			Right:    prop,
		}
		key, val, ok := extractEqFromAST(binOp, "n", nil)
		if !ok {
			t.Fatal("expected ok=true")
		}
		if key != "name" || val != expr.StringValue("Bob") {
			t.Errorf("got key=%q val=%v", key, val)
		}
	})

	t.Run("non-BinaryOp node", func(t *testing.T) {
		_, _, ok := extractEqFromAST(&ast.StringLiteral{Value: "x"}, "n", nil)
		if ok {
			t.Fatal("expected ok=false for non-BinaryOp")
		}
	})

	t.Run("BinaryOp with wrong operator", func(t *testing.T) {
		binOp := &ast.BinaryOp{
			Left:     prop,
			Operator: "<>",
			Right:    &ast.StringLiteral{Value: "x"},
		}
		_, _, ok := extractEqFromAST(binOp, "n", nil)
		if ok {
			t.Fatal("expected ok=false for non-= operator")
		}
	})

	t.Run("left=Property wrong nodeVar", func(t *testing.T) {
		binOp := &ast.BinaryOp{
			Left:     prop,
			Operator: "=",
			Right:    &ast.StringLiteral{Value: "x"},
		}
		_, _, ok := extractEqFromAST(binOp, "m", nil) // nodeVar "m", not "n"
		if ok {
			t.Fatal("expected ok=false for wrong nodeVar")
		}
	})

	t.Run("left=Property right=unsupported expression", func(t *testing.T) {
		binOp := &ast.BinaryOp{
			Left:     prop,
			Operator: "=",
			Right:    &ast.Variable{Name: "other"}, // not a literal
		}
		_, _, ok := extractEqFromAST(binOp, "n", nil)
		if ok {
			t.Fatal("expected ok=false when right is not a literal")
		}
	})

	t.Run("int literal right side", func(t *testing.T) {
		binOp := &ast.BinaryOp{
			Left:     prop,
			Operator: "=",
			Right:    &ast.IntLiteral{Value: 30},
		}
		key, val, ok := extractEqFromAST(binOp, "n", nil)
		if !ok {
			t.Fatal("expected ok=true for int literal")
		}
		if key != "name" || val != expr.IntegerValue(30) {
			t.Errorf("got key=%q val=%v", key, val)
		}
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// resolveSeekValue — all literal branches + parameter (bound/unbound/unsupported)
// ─────────────────────────────────────────────────────────────────────────────

func TestResolveSeekValue_AllBranches(t *testing.T) {
	t.Parallel()

	params := map[string]expr.Value{
		"name": expr.StringValue("Alice"),
	}

	cases := []struct {
		name    string
		value   string
		params  map[string]expr.Value
		wantErr bool
		wantVal expr.Value
	}{
		{
			name:    "double-quoted string",
			value:   `"hello"`,
			wantVal: expr.StringValue("hello"),
		},
		{
			name:    "single-quoted string",
			value:   `'world'`,
			wantVal: expr.StringValue("world"),
		},
		{
			name:    "bool true",
			value:   "true",
			wantVal: expr.BoolValue(true),
		},
		{
			name:    "bool false",
			value:   "false",
			wantVal: expr.BoolValue(false),
		},
		{
			name:    "integer",
			value:   "42",
			wantVal: expr.IntegerValue(42),
		},
		{
			name:    "param bound",
			value:   "$name",
			params:  params,
			wantVal: expr.StringValue("Alice"),
		},
		{
			name:    "param unbound nil params",
			value:   "$missing",
			params:  nil,
			wantVal: expr.Null,
		},
		{
			name:    "param unbound params present",
			value:   "$missing",
			params:  params,
			wantVal: expr.Null,
		},
		{
			name:    "unsupported value",
			value:   "???",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSeekValue(tc.value, tc.params)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantVal {
				t.Errorf("got %v, want %v", got, tc.wantVal)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// aggregateFactory — all function branches including unknown-function error
// ─────────────────────────────────────────────────────────────────────────────

func TestAggregateFactory_AllBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fn       string
		argument string
		wantErr  bool
	}{
		{"count", "", false},
		{"count", "n", false},
		{"sum", "x", false},
		{"avg", "x", false},
		{"min", "x", false},
		{"max", "x", false},
		{"collect", "x", false},
		{"stdev", "x", false},
		{"stdevp", "x", false},
		{"UNKNOWN_FUNC", "x", true},
	}

	for _, tc := range cases {
		t.Run(tc.fn+"_"+tc.argument, func(t *testing.T) {
			f, err := aggregateFactory(tc.fn, tc.argument, expr.Null, funcs.DefaultMaxCollectItems)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if f == nil {
				t.Fatal("expected non-nil factory")
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// buildIndexSeekOperator — direct white-box call with a real Manager + hash index
// ─────────────────────────────────────────────────────────────────────────────

func TestBuildIndexSeekOperator_NilManager(t *testing.T) {
	t.Parallel()

	p := ir.NewNodeByIndexSeek("n", "Person", "name", "'Alice'")
	schema := make(map[string]int)

	_, err := buildIndexSeekOperator(p, nil, schema, nil, nil)
	if err == nil {
		t.Fatal("expected error when index manager is nil")
	}
}

func TestBuildIndexSeekOperator_NoMatchingIndex(t *testing.T) {
	t.Parallel()

	g := lpgtest.StringFloat64(t)
	mgr := index.NewManager()
	// Install a bool hash index; it satisfies neither hashStringLookup nor
	// hashInt64Lookup, so the previous engine's planner built no hash seek for any seek value.
	idx := hash.New[bool]()
	if err := mgr.CreateIndex("bool_hash", idx); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}

	p := ir.NewNodeByIndexSeek("n", "Person", "name", "'Alice'")
	schema := make(map[string]int)

	_, err := buildIndexSeekOperator(p, nil, schema, mgr, labelSrcFromView(portBView(t, g)))
	if err == nil {
		t.Fatal("expected error when no matching hash index found")
	}
}
