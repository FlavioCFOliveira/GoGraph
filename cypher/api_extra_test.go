package cypher_test

// api_extra_test.go — supplementary tests to bring github.com/FlavioCFOliveira/GoGraph/cypher above the
// 75% coverage gate. Targets: NewEngineWithRegistry, Record(), label scan,
// selection, expand, projection, and unsupported plan root error.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ─────────────────────────────────────────────────────────────────────────────
// Helper: graph with labeled nodes
// ─────────────────────────────────────────────────────────────────────────────

// newLabeledGraph creates a graph with n nodes all tagged with the given label.
func newLabeledGraph(tb testing.TB, n int, label string) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	for i := range n {
		node := string(rune('A'+i%26)) + string(rune('0'+i%10))
		if err := g.SetNodeLabel(node, label); err != nil {
			tb.Fatalf("SetNodeLabel: %v", err)
		}
	}
	return g
}

// ─────────────────────────────────────────────────────────────────────────────
// NewEngineWithRegistry
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_NewEngineWithRegistry(t *testing.T) {
	t.Parallel()
	g := newGraph(t, 3)
	eng := cypher.NewEngineWithRegistry(g, funcs.DefaultRegistry)

	res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	var count int
	for res.Next() {
		count++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	if count != 3 {
		t.Errorf("expected 3 rows, got %d", count)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Result.Record() — retrieve column values from a row
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_Record(t *testing.T) {
	t.Parallel()
	g := newGraph(t, 1)
	eng := cypher.NewEngine(g)

	res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	if !res.Next() {
		t.Fatal("expected at least one row")
	}
	rec := res.Record()
	if rec == nil {
		t.Fatal("Record() returned nil")
	}
	// The record must contain the column "n".
	if _, ok := rec["n"]; !ok {
		t.Errorf("Record() missing column 'n', got %v", rec)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// NodeByLabelScan — MATCH (n:Person) RETURN n
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_LabelScan_Match(t *testing.T) {
	t.Parallel()
	g := newLabeledGraph(t, 4, "Person")
	eng := cypher.NewEngine(g)

	res, err := eng.Run(context.Background(), "MATCH (n:Person) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	var count int
	for res.Next() {
		count++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	if count != 4 {
		t.Errorf("expected 4 Person rows, got %d", count)
	}
}

func TestEngine_LabelScan_UnknownLabel(t *testing.T) {
	t.Parallel()
	g := newGraph(t, 3) // no labels
	eng := cypher.NewEngine(g)

	res, err := eng.Run(context.Background(), "MATCH (n:Ghost) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	var count int
	for res.Next() {
		count++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	// No nodes have label Ghost; should return 0 rows.
	if count != 0 {
		t.Errorf("expected 0 rows for unknown label, got %d", count)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Selection — MATCH (n) WHERE n.name = $v RETURN n  (real property filter)
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_Selection_PropertyFilter(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	// Three nodes: two matching, one not.
	if err := g.SetNodeProperty("n1", "name", lpg.StringValue("match")); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}
	if err := g.SetNodeProperty("n2", "name", lpg.StringValue("match")); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}
	if err := g.SetNodeProperty("n3", "name", lpg.StringValue("skip")); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}

	eng := cypher.NewEngine(g)

	// WHERE predicate uses a parameter to avoid the integer-literal grammar gap.
	params := map[string]expr.Value{"v": expr.StringValue("match")}
	res, err := eng.Run(context.Background(), "MATCH (n) WHERE n.name = $v RETURN n", params)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	var count int
	for res.Next() {
		count++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	const want = 2
	if count != want {
		t.Errorf("expected %d rows after property filter, got %d", want, count)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Expand — MATCH (n)-[r]->(m) RETURN n  (one row per relationship)
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_Expand_NoEdges(t *testing.T) {
	t.Parallel()
	// Graph with 3 nodes but no edges: MATCH (n)-[r]->(m) must return 0 rows.
	const n = 3
	g := newGraph(t, n)
	eng := cypher.NewEngine(g)

	res, err := eng.Run(context.Background(), "MATCH (n)-[r]->(m) RETURN n", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	var count int
	for res.Next() {
		count++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 rows (no edges), got %d", count)
	}
}

func TestEngine_Expand_WithEdges(t *testing.T) {
	t.Parallel()
	// Directed graph: A→B, A→C — MATCH (n)-[r]->(m) RETURN n,m must return 2 rows.
	g := lpgtest.StringFloat64(t)
	if err := g.AddEdge("A", "B", 1.0); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	if err := g.AddEdge("A", "C", 1.0); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	eng := cypher.NewEngine(g)

	res, err := eng.Run(context.Background(), "MATCH (n)-[r]->(m) RETURN n, m", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	type pair struct{ n, m string }
	var rows []pair
	for res.Next() {
		rec := res.Record()
		nv := rec["n"]
		mv := rec["m"]
		rows = append(rows, pair{
			n: fmt.Sprintf("%v", nv),
			m: fmt.Sprintf("%v", mv),
		})
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	if len(rows) != 2 {
		t.Errorf("expected 2 rows, got %d: %v", len(rows), rows)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Projection alias resolution path
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_Projection_Alias(t *testing.T) {
	t.Parallel()
	g := newGraph(t, 2)
	eng := cypher.NewEngine(g)

	// RETURN n AS node — exercises Projection with explicit alias.
	res, err := eng.Run(context.Background(), "MATCH (n) RETURN n AS node", nil)
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	defer res.Close()

	cols := res.Columns()
	if len(cols) != 1 || cols[0] != "node" {
		t.Errorf("Columns() = %v, want [node]", cols)
	}
	var count int
	for res.Next() {
		count++
	}
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Plan cache hit — same query produces identical results on second run
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_LabelScan_PlanCacheHit(t *testing.T) {
	t.Parallel()
	g := newLabeledGraph(t, 2, "Employee")
	eng := cypher.NewEngine(g)

	const query = "MATCH (n:Employee) RETURN n"
	for i := range 3 {
		res, err := eng.Run(context.Background(), query, nil)
		if err != nil {
			t.Fatalf("Run[%d] error: %v", i, err)
		}
		var count int
		for res.Next() {
			count++
		}
		res.Close()
		if count != 2 {
			t.Errorf("Run[%d]: got %d rows, want 2", i, count)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Params passed through do not break basic execution
// ─────────────────────────────────────────────────────────────────────────────

func TestEngine_WithParams_NoError(t *testing.T) {
	t.Parallel()
	g := newGraph(t, 2)
	eng := cypher.NewEngine(g)

	params := map[string]expr.Value{"limit": expr.IntegerValue(10)}
	res, err := eng.Run(context.Background(), "MATCH (n) RETURN n", params)
	if err != nil {
		t.Fatalf("Run with params error: %v", err)
	}
	defer res.Close()
	for res.Next() {
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// BindParams — type conversion coverage
// ─────────────────────────────────────────────────────────────────────────────

func TestBindParams_TypeConversions(t *testing.T) {
	t.Parallel()
	t.Run("nil map", func(t *testing.T) {
		out, err := cypher.BindParams(nil)
		if err != nil {
			t.Fatal(err)
		}
		if out != nil {
			t.Fatalf("expected nil, got %v", out)
		}
	})

	t.Run("integer types", func(t *testing.T) {
		in := map[string]any{
			"i":   int(1),
			"i8":  int8(2),
			"i16": int16(3),
			"i32": int32(4),
			"i64": int64(5),
		}
		out, err := cypher.BindParams(in)
		if err != nil {
			t.Fatal(err)
		}
		for k, want := range map[string]int64{"i": 1, "i8": 2, "i16": 3, "i32": 4, "i64": 5} {
			got, ok := out[k].(expr.IntegerValue)
			if !ok || int64(got) != want {
				t.Errorf("key %q: got %v, want %d", k, out[k], want)
			}
		}
	})

	t.Run("uint types", func(t *testing.T) {
		in := map[string]any{"u": uint(7), "u64": uint64(99)}
		out, err := cypher.BindParams(in)
		if err != nil {
			t.Fatal(err)
		}
		if int64(out["u"].(expr.IntegerValue)) != 7 {
			t.Errorf("uint: got %v", out["u"])
		}
		if int64(out["u64"].(expr.IntegerValue)) != 99 {
			t.Errorf("uint64: got %v", out["u64"])
		}
	})

	t.Run("float types", func(t *testing.T) {
		in := map[string]any{"f32": float32(1.5), "f64": float64(2.5)}
		out, err := cypher.BindParams(in)
		if err != nil {
			t.Fatal(err)
		}
		if float64(out["f32"].(expr.FloatValue)) != float64(float32(1.5)) {
			t.Errorf("float32: got %v", out["f32"])
		}
		if float64(out["f64"].(expr.FloatValue)) != 2.5 {
			t.Errorf("float64: got %v", out["f64"])
		}
	})

	t.Run("bool and string and nil", func(t *testing.T) {
		in := map[string]any{"b": true, "s": "hello", "n": nil}
		out, err := cypher.BindParams(in)
		if err != nil {
			t.Fatal(err)
		}
		if out["b"] != expr.BoolValue(true) {
			t.Errorf("bool: got %v", out["b"])
		}
		if out["s"] != expr.StringValue("hello") {
			t.Errorf("string: got %v", out["s"])
		}
		if out["n"] != expr.Null {
			t.Errorf("nil: got %v", out["n"])
		}
	})

	t.Run("passthrough expr.Value", func(t *testing.T) {
		v := expr.IntegerValue(42)
		out, err := cypher.BindParams(map[string]any{"x": v})
		if err != nil {
			t.Fatal(err)
		}
		if out["x"] != v {
			t.Errorf("passthrough: got %v", out["x"])
		}
	})

	t.Run("list recursive", func(t *testing.T) {
		in := map[string]any{"l": []any{int(1), "two", true}}
		out, err := cypher.BindParams(in)
		if err != nil {
			t.Fatal(err)
		}
		l, ok := out["l"].(expr.ListValue)
		if !ok || len(l) != 3 {
			t.Fatalf("list: got %v", out["l"])
		}
		if l[0] != expr.IntegerValue(1) || l[1] != expr.StringValue("two") || l[2] != expr.BoolValue(true) {
			t.Errorf("list elements: %v", l)
		}
	})

	t.Run("map recursive", func(t *testing.T) {
		in := map[string]any{"m": map[string]any{"k": "v"}}
		out, err := cypher.BindParams(in)
		if err != nil {
			t.Fatal(err)
		}
		m, ok := out["m"].(expr.MapValue)
		if !ok {
			t.Fatalf("map: got %T", out["m"])
		}
		if m["k"] != expr.StringValue("v") {
			t.Errorf("map value: got %v", m["k"])
		}
	})

	t.Run("unsupported type error", func(t *testing.T) {
		in := map[string]any{"bad": struct{}{}}
		_, err := cypher.BindParams(in)
		if err == nil {
			t.Fatal("expected error for unsupported type")
		}
	})
}

func TestRunAny_Basic(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	if err := g.AddNode("A"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	if err := g.AddNode("B"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	eng := cypher.NewEngine(g)

	res, err := eng.RunAny(context.Background(), "MATCH (n) RETURN n", map[string]any{"x": int(1)})
	if err != nil {
		t.Fatalf("RunAny error: %v", err)
	}
	defer res.Close()
	var count int
	for res.Next() {
		count++
	}
	if count != 2 {
		t.Errorf("got %d rows, want 2", count)
	}
}

func TestRunInTxAny_Basic(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)

	res, err := eng.RunInTxAny(context.Background(), "CREATE (n:Test)", map[string]any{"x": "hello"})
	if err != nil {
		t.Fatalf("RunInTxAny error: %v", err)
	}
	defer res.Close()
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		t.Fatalf("iteration error: %v", err)
	}
}

func TestRun_ParamTypeMismatch_Error(t *testing.T) {
	t.Parallel()
	// The engine enforces parameter types only where a property-type constraint
	// declares the property's type (D655): IS :: STRING proves n.name is a
	// String, so an Integer parameter is a genuine type mismatch.
	g, eng := newPersonGraph(t, 2, true)
	_ = g
	if err := drainWrite(eng.Run(context.Background(),
		"CREATE CONSTRAINT person_name_str FOR (n:Person) REQUIRE n.name IS :: STRING", nil)); err != nil {
		t.Fatalf("CREATE CONSTRAINT: %v", err)
	}

	params := map[string]expr.Value{"p": expr.IntegerValue(42)}
	_, err := eng.Run(context.Background(), "MATCH (n:Person) WHERE n.name = $p RETURN n", params)
	if err == nil {
		t.Fatal("expected type mismatch error for integer param where string index expected")
	}
	var pte *sema.ParamTypeError
	if !errors.As(err, &pte) {
		t.Fatalf("expected *sema.ParamTypeError, got %T: %v", err, err)
	}
	if pte.Name != "p" {
		t.Errorf("ParamTypeError.Name = %q, want %q", pte.Name, "p")
	}
}
