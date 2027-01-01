package cypher

// rowctx_overflow_test.go — the four name-addressing consumer classes of the
// slot-plus-overflow RowContext (rmp #2876), and the proof that the shapes the
// plan resolves carry no overflow map at all (rmp #2210).
//
// Each consumer below reads bindings BY NAME. After #2876 a name may live in a
// plan-time slot, in the overflow map, or in an overflow entry that shadows a
// slot; every test runs the consumer over each of those forms and requires the
// answer the name-keyed map gave.
//
// Layer: short.

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// rowForms returns the same bindings held as a plan-time slot context, as an
// overflow-only context, and split between the two, keyed by a label for the
// failure message. A nil value in b is an unbound slot in the slot forms.
func rowForms(b map[string]expr.Value) map[string]expr.RowContext {
	names := make([]string, 0, len(b))
	for n := range b {
		names = append(names, n)
	}
	slices.Sort(names)
	slots := make([]expr.Value, len(names))
	over := make(map[string]expr.Value, len(b))
	for i, n := range names {
		slots[i] = b[n]
		if b[n] != nil {
			over[n] = b[n]
		}
	}
	mixed := expr.NewRowContext(expr.NewRowLayout(names[:len(names)/2]), slices.Clone(slots[:len(names)/2]))
	for _, n := range names[len(names)/2:] {
		if b[n] != nil {
			mixed.Set(n, b[n])
		}
	}
	return map[string]expr.RowContext{
		"slots":    expr.NewRowContext(expr.NewRowLayout(names), slots),
		"overflow": expr.RowContextOf(over),
		"mixed":    mixed,
	}
}

// overflowFixture is hub-[:K]->q1, hub-[:K]->q2, hub-[:K]->r1, hub-[:J]->q3, with
// q1, q2 and q3 labelled Q.
func overflowFixture(t *testing.T) (*lpg.Graph[string, float64], expr.NodeValue, expr.NodeValue) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for _, k := range []string{"hub", "q1", "q2", "q3", "r1"} {
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"q1", "q2", "q3"} {
		if err := g.SetNodeLabel(k, "Q"); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range [][3]string{{"hub", "q1", "K"}, {"hub", "q2", "K"}, {"hub", "r1", "K"}, {"hub", "q3", "J"}} {
		if err := g.AddEdgeLabeled(e[0], e[1], 1, e[2]); err != nil {
			t.Fatal(err)
		}
	}
	hub := lpgtest.NodeID(t, g, "hub")
	q1 := lpgtest.NodeID(t, g, "q1")
	return g, expr.NodeValue{ID: uint64(hub)}, expr.NodeValue{ID: uint64(q1)}
}

// matchPattern parses `MATCH <text> RETURN 1` and returns its pattern.
func matchPatternAST(t *testing.T, text string) *ast.Pattern {
	t.Helper()
	q, err := parser.Parse("MATCH " + text + " RETURN 1")
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	sq := q.(*ast.SingleQuery)
	return sq.ReadingClauses[0].(*ast.Match).Pattern
}

// TestRowCtxOverflow_DegreeAndLabelledHop covers the degree and labelled-hop
// rewrites, which key by pattern variable names: the anchor must be found bound,
// and a bound far variable must veto the rewrite, whichever form holds the name.
func TestRowCtxOverflow_DegreeAndLabelledHop(t *testing.T) {
	t.Parallel()
	g, hub, q1 := overflowFixture(t)
	view := portCView(t, g)
	degPat := matchPatternAST(t, "(a)-[:K]->(b)")
	hopPat := matchPatternAST(t, "(a)-[:K]->(b:Q)")

	for label, row := range rowForms(map[string]expr.Value{"a": hub, "other": expr.IntegerValue(1), "zz": nil}) {
		sh, ok := recogniseDegreePattern(degPat, nil, row)
		if !ok {
			t.Fatalf("%s: degree shape not recognised with a bound anchor", label)
		}
		if n, ok := sh.count(view, nil, row, -1); !ok || n != 3 {
			t.Errorf("%s: degree count = (%d, %v), want (3, true)", label, n, ok)
		}
		hs, ok := recogniseLabelledHopPattern(hopPat, nil, row)
		if !ok {
			t.Fatalf("%s: labelled-hop shape not recognised with a bound anchor", label)
		}
		if n, ok := hs.count(view, nil, row, -1); !ok || n != 2 {
			t.Errorf("%s: labelled-hop count = (%d, %v), want (2, true)", label, n, ok)
		}
	}
	// A bound far variable vetoes both rewrites, in every form, and so does one
	// bound only by an evaluation-time shadow over a slot context.
	forms := rowForms(map[string]expr.Value{"a": hub, "b": q1})
	forms["shadow"] = expr.NewRowContext(expr.NewRowLayout([]string{"a"}), []expr.Value{hub}).With("b", q1)
	for label, row := range forms {
		if _, ok := recogniseDegreePattern(degPat, nil, row); ok {
			t.Errorf("%s: degree shape recognised although the far variable is bound", label)
		}
		if _, ok := recogniseLabelledHopPattern(hopPat, nil, row); ok {
			t.Errorf("%s: labelled-hop shape recognised although the far variable is bound", label)
		}
	}
	// An unbound anchor — a nil slot — is not a bound anchor.
	for label, row := range rowForms(map[string]expr.Value{"a": nil, "x": expr.IntegerValue(1)}) {
		if _, ok := recogniseDegreePattern(degPat, nil, row); ok {
			t.Errorf("%s: degree shape recognised with an unbound anchor", label)
		}
	}
}

// TestRowCtxOverflow_PatternEvaluator covers the pattern evaluator, which reads
// bound endpoints by name and binds the pattern's own variables on a clone at
// evaluation time.
func TestRowCtxOverflow_PatternEvaluator(t *testing.T) {
	t.Parallel()
	g, hub, q1 := overflowFixture(t)
	pe := newPatternEvaluator(portCView(t, g), 0)
	q := parsePathPattern(t, "(a)-[:K]->(b:Q)")
	for label, row := range rowForms(map[string]expr.Value{"a": hub, "b": q1}) {
		v, err := pe.EvalPattern(context.Background(), q, row, nil)
		if err != nil || v != expr.BoolValue(true) {
			t.Errorf("%s: (hub)-[:K]->(q1:Q) = (%v, %v), want true", label, v, err)
		}
	}
	// b bound to a node the hub does not reach over :K.
	r1 := lpgtest.NodeID(t, g, "q3")
	for label, row := range rowForms(map[string]expr.Value{"a": hub, "b": expr.NodeValue{ID: uint64(r1)}}) {
		v, err := pe.EvalPattern(context.Background(), q, row, nil)
		if err != nil || v != expr.BoolValue(false) {
			t.Errorf("%s: (hub)-[:K]->(q3) = (%v, %v), want false", label, v, err)
		}
	}
}

// parsePathPattern parses `MATCH <text> RETURN 1` and returns its single path.
func parsePathPattern(t *testing.T, text string) *ast.PathPattern {
	t.Helper()
	p := matchPatternAST(t, text)
	if len(p.Paths) != 1 {
		t.Fatalf("%q: want one path, got %d", text, len(p.Paths))
	}
	return p.Paths[0]
}

// TestRowCtxOverflow_CloneRowBindsEvalTimeNames covers cloneRow, whose callers bind
// names that no plan layout holds: the clone must see them, and the source row must
// not, whether the name is new, held in a slot, or held in the overflow map.
func TestRowCtxOverflow_CloneRowBindsEvalTimeNames(t *testing.T) {
	t.Parallel()
	layout := expr.NewRowLayout([]string{"a", "b"})
	slots := []expr.Value{expr.IntegerValue(1), expr.IntegerValue(2)}
	src := expr.NewRowContext(layout, slots)
	src.Set("o", expr.IntegerValue(3))

	cl := cloneRow(src)
	cl.Set("new", expr.IntegerValue(10)) // a pattern variable the plan never saw
	cl.Set("a", expr.IntegerValue(11))   // rebinding a slot name
	cl.Set("o", expr.IntegerValue(13))   // rebinding an overflow name

	want := map[string]expr.Value{"a": expr.IntegerValue(11), "b": expr.IntegerValue(2), "o": expr.IntegerValue(13), "new": expr.IntegerValue(10)}
	for n, w := range want {
		if v, ok := cl.Get(n); !ok || v != w {
			t.Errorf("clone %q = (%v, %v), want %v", n, v, ok, w)
		}
	}
	if slots[0] != expr.IntegerValue(1) {
		t.Errorf("a write to the clone reached the source slots: %v", slots[0])
	}
	if v, _ := src.Get("o"); v != expr.IntegerValue(3) {
		t.Errorf("a write to the clone reached the source overflow map: %v", v)
	}
	if _, ok := src.Get("new"); ok {
		t.Error("a name bound on the clone appeared on the source")
	}
	// A clone of an evaluation-time derived row owns its slots too.
	derived := src.With("w", expr.IntegerValue(5))
	dc := cloneRow(derived)
	dc.Set("b", expr.IntegerValue(22))
	if slots[1] != expr.IntegerValue(2) {
		t.Errorf("a write to a clone of a With row reached the shared slots: %v", slots[1])
	}
	if v, _ := dc.Get("w"); v != expr.IntegerValue(5) {
		t.Errorf("clone of a With row lost its evaluation-time binding: %v", v)
	}
}

// TestRowCtxOverflow_OuterVarsEnumeration covers the subquery evaluator's
// enumeration of every bound name: each bound name exactly once, sorted, from
// slots and overflow alike, and no unbound slot.
func TestRowCtxOverflow_OuterVarsEnumeration(t *testing.T) {
	t.Parallel()
	layout := expr.NewRowLayout([]string{"z", "a", "unbound", "m"})
	row := expr.NewRowContext(layout, []expr.Value{expr.IntegerValue(1), expr.IntegerValue(2), nil, expr.IntegerValue(3)})
	row.Set("b", expr.IntegerValue(4))             // overflow
	row.Set("nul", expr.Null)                      // a bound NULL
	shadow := row.With("a", expr.StringValue("x")) // shadows a slot: still one name
	shadow = shadow.With("c", expr.IntegerValue(5))

	if got, want := outerVarsFromRow(row), []string{"a", "b", "m", "nul", "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("outerVarsFromRow(row) = %v, want %v", got, want)
	}
	if got, want := outerVarsFromRow(shadow), []string{"a", "b", "c", "m", "nul", "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("outerVarsFromRow(shadow) = %v, want %v", got, want)
	}
}

// TestRowCtxOverflow_ShowProjectionNames covers SHOW, whose WHERE and RETURN are
// evaluated over yielded projection-output names held in the overflow map.
func TestRowCtxOverflow_ShowProjectionNames(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	mustRun(t, eng, `CREATE CONSTRAINT uq FOR (n:P) REQUIRE n.k IS UNIQUE`)
	mustRun(t, eng, `CREATE CONSTRAINT nn FOR (n:P) REQUIRE n.j IS NOT NULL`)
	r, err := eng.Run(context.Background(), `SHOW CONSTRAINTS YIELD name AS cname, type WHERE type = 'UNIQUE' RETURN cname + '!' AS out`, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []expr.Value
	for r.Next() {
		got = append(got, r.ValueAt(0))
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if len(got) != 1 || got[0] != expr.StringValue("uq!") {
		t.Errorf("SHOW … YIELD … WHERE … RETURN = %v, want [uq!]", got)
	}
}

// TestRowCtx_ResolvableShapesCarryNoOverflow pins rmp #2210's first criterion
// structurally: every context the plan's binding ladder builds — eager, pooled,
// pooled-owned and the write-side mutator form — holds its bindings in slots and
// carries NO overflow map, so evaluating a variable over it performs no map
// operation. Only an evaluation-time binding creates the map.
func TestRowCtx_ResolvableShapesCarryNoOverflow(t *testing.T) {
	t.Parallel()
	schema := map[string]int{"a": 0, "b": 1, "c": 2}
	row := exec.Row{expr.IntegerValue(1001), expr.IntegerValue(1002), expr.StringValue("s")}
	bp := newRowBindPlan(newRowSchema(schema), nil, nil, nil)

	noOverflow := func(label string, ctx expr.RowContext) {
		t.Helper()
		if !reflect.ValueOf(ctx).FieldByName("extra").IsNil() {
			t.Errorf("%s: the context carries an overflow map", label)
		}
		for name, col := range schema {
			if v, ok := ctx.Get(name); !ok || v != row[col] {
				t.Errorf("%s: %q = (%v, %v), want %v", label, name, v, ok, row[col])
			}
		}
	}
	noOverflow("eager", buildRowCtxWithUse(row, bp))

	p := acquireRowCtx(bp.rs.width)
	slots := p.slotsFor(bp.rs.width)
	populateRowCtx(slots, row, bp, p)
	noOverflow("pooled", expr.NewRowContext(bp.rowLayout(), slots))
	releaseRowCtx(p)

	noOverflow("mutator", buildRowCtxFromMutator(row, newMutatorRowSchema(schema), nil, nil, nil))

	// The evaluator reads through the same contexts: `a + b` over the pooled path.
	v, err := evalRowPooled(&ast.BinaryOp{Left: &ast.Variable{Name: "a"}, Operator: "+", Right: &ast.Variable{Name: "b"}}, row, bp, nil, nil)
	if err != nil || v != expr.IntegerValue(2003) {
		t.Errorf("a + b over the pooled slots = (%v, %v), want 2003", v, err)
	}
}

// TestRowContextFallbackKindsEngine completes expr's fallback-totality test with the
// kinds that need the engine: EXISTS and COUNT subqueries, a pattern comprehension
// and a pattern predicate, each also with a variable that shadows a bound one.
func TestRowContextFallbackKindsEngine(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	mustRun(t, eng, `CREATE (h:H {k: 1})-[:R]->(:T {v: 10}), (h)-[:R]->(:T {v: 20}), (:H {k: 2})`)
	cases := []struct {
		kind, q string
		want    []expr.Value
	}{
		{"ExistsSubquery", `MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN EXISTS { MATCH (h)-[:R]->(t) WHERE t.v > k } AS out`,
			[]expr.Value{expr.BoolValue(true), expr.BoolValue(false)}},
		{"CountSubquery", `MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN COUNT { MATCH (h)-[:R]->(t) } + k AS out`,
			[]expr.Value{expr.IntegerValue(3), expr.IntegerValue(2)}},
		{"PatternComprehension", `MATCH (h:H) WITH h, h.k AS k ORDER BY k RETURN size([(h)-[:R]->(t) WHERE t.v > k | t.v + k]) AS out`,
			[]expr.Value{expr.IntegerValue(2), expr.IntegerValue(0)}},
		{"PatternComprehension/shadowing", `MATCH (h:H), (t:T) WITH h, t ORDER BY h.k, t.v LIMIT 1 RETURN [(h)-[:R]->(t) | t.v] AS out`,
			[]expr.Value{expr.ListValue{expr.IntegerValue(10)}}},
		{"PatternPredicate", `MATCH (h:H) WITH h, h.k AS k WHERE (h)-[:R]->(:T {v: 10}) RETURN k AS out`,
			[]expr.Value{expr.IntegerValue(1)}},
		{"ListComprehension/shadowing-row-var", `MATCH (h:H) WITH h.k AS k ORDER BY k RETURN [k IN [k, 5] | k * 2] AS out`,
			[]expr.Value{expr.ListValue{expr.IntegerValue(2), expr.IntegerValue(10)}, expr.ListValue{expr.IntegerValue(4), expr.IntegerValue(10)}}},
	}
	for _, c := range cases {
		r, err := eng.Run(context.Background(), c.q, nil)
		if err != nil {
			t.Errorf("%s: %v", c.kind, err)
			continue
		}
		var got []expr.Value
		for r.Next() {
			got = append(got, r.ValueAt(0))
		}
		if err := r.Err(); err != nil {
			t.Errorf("%s: %v", c.kind, err)
		}
		_ = r.Close()
		if len(got) != len(c.want) {
			t.Errorf("%s: %d rows %v, want %v", c.kind, len(got), got, c.want)
			continue
		}
		for i := range got {
			if !expr.Equivalent(got[i], c.want[i]) || got[i].Kind() != c.want[i].Kind() {
				t.Errorf("%s: row %d = %v, want %v", c.kind, i, got[i], c.want[i])
			}
		}
	}
}
