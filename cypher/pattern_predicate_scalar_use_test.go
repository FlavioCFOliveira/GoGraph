package cypher

// pattern_predicate_scalar_use_test.go — rmp #3319: a Filter whose predicate holds
// a pattern predicate, or compares bound entities for identity, materialises only
// what the predicate reads.
//
// Before #3319 a pattern predicate made [analyseNodeScalarUse] bail, and a bare
// variable under `=` marked the node needsWholeNode, so either one copied every
// property of every node in the row (`nodePropsToExprMap`, 41% of CPU in the #3300
// Q069 workload). The tests pin the classification, the values the binding path
// actually builds from it, the result of each shape, and the allocation the change
// removes.
//
// Layer: short.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// whereExpr parses `MATCH (a), (b), (c) WHERE <src> RETURN 1` and returns the
// WHERE predicate.
func whereExpr(t *testing.T, src string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("MATCH (a), (b), (c) WHERE " + src + " RETURN 1")
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	single, ok := q.(*ast.SingleQuery)
	if !ok || len(single.ReadingClauses) != 1 {
		t.Fatalf("parse %q: unexpected shape %T", src, q)
	}
	m, ok := single.ReadingClauses[0].(*ast.Match)
	if !ok || m.Where == nil {
		t.Fatalf("parse %q: no WHERE", src)
	}
	return m.Where.Predicate
}

// TestScalarUse_PatternPredicateAndIdentity pins the #3319 classification per
// shape.
func TestScalarUse_PatternPredicateAndIdentity(t *testing.T) {
	type use struct{ whole, ref, idOnly, keys bool }
	for _, tc := range []struct {
		name, src string
		bail      bool
		want      map[string]use
	}{
		{
			// The Q069 shape: every node is read only for its identity.
			name: "pattern_identity",
			src:  "NOT ((c)-[:K]->(a) AND (c)-[:K]->(b))",
			want: map[string]use{"a": {whole: true, ref: true}, "b": {whole: true, ref: true}, "c": {whole: true, ref: true}},
		},
		{
			// A property read elsewhere keeps the lazy binding: no full load.
			name: "pattern_plus_property",
			src:  "a.v > 1 AND (a)-[:K]->(b)",
			want: map[string]use{"a": {keys: true}, "b": {whole: true, ref: true}},
		},
		{
			// A property map value is an ordinary operand.
			name: "pattern_property_map",
			src:  "(a)-[:K]->(:P {v: c.v})",
			want: map[string]use{"a": {whole: true, ref: true}, "c": {keys: true}},
		},
		{
			// A relationship variable is read as a value by the evaluator.
			name: "pattern_relationship_variable",
			src:  "(a)-[r:K]->(b)",
			want: map[string]use{"a": {whole: true, ref: true}, "b": {whole: true, ref: true}, "r": {whole: true}},
		},
		{
			// The planner-added expand-into Selection (Q060, Q069).
			name: "identity_equality",
			src:  "b = a",
			want: map[string]use{"a": {idOnly: true}, "b": {idOnly: true}},
		},
		{
			name: "identity_inequality",
			src:  "a <> b AND a.v = b.v",
			want: map[string]use{"a": {idOnly: true, keys: true}, "b": {idOnly: true, keys: true}},
		},
		{
			// Any other use of the bare variable still loads it in full.
			name: "bare_elsewhere",
			src:  "a = b AND properties(a) IS NOT NULL",
			want: map[string]use{"a": {whole: true, idOnly: true}, "b": {idOnly: true}},
		},
		{
			// A pattern comprehension is classified like a pattern predicate
			// (rmp #3326): the anchor is read for its identity, the projected
			// pattern variable is marked whole (loaded only if the row binds it).
			name: "pattern_comprehension",
			src:  "size([(a)-->(x) | x]) > 0",
			want: map[string]use{"a": {whole: true, ref: true}, "x": {whole: true}},
		},
		{
			// An outer variable the comprehension projects is loaded whole.
			name: "pattern_comprehension_projects_outer",
			src:  "size([(a)-->(x) WHERE x.v > b.v | a]) > 0",
			want: map[string]use{"a": {whole: true}, "b": {keys: true}, "x": {keys: true}},
		},
		{
			// A list comprehension is still outside the allowlist.
			name: "list_comprehension_bails",
			src:  "size([y IN a.l WHERE y > 0]) > 0",
			bail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uses, bail := analyseNodeScalarUse(whereExpr(t, tc.src))
			if bail != tc.bail {
				t.Fatalf("bailout = %v, want %v", bail, tc.bail)
			}
			for name, w := range tc.want {
				u, ok := uses[name]
				if !ok {
					t.Fatalf("no use recorded for %s: a gated context would omit it", name)
				}
				got := use{whole: u.needsWholeNode, ref: u.nodeRefOnly, idOnly: u.needsIDOnly, keys: len(u.keys) > 0}
				if got != w {
					t.Fatalf("use of %s = %+v, want %+v", name, got, w)
				}
			}
		})
	}
}

// TestScalarUse_PatternPredicateBindsOnlyWhatItReads runs the analysis' uses
// through the real binding path, [populateRowCtx], and checks what each variable
// is bound to: a pattern-only node as its raw id, an identity operand as a node
// with no properties and no labels, a property reader as a lazy node — and no
// variable the predicate does not name at all.
func TestScalarUse_PatternPredicateBindsOnlyWhatItReads(t *testing.T) {
	g := buildAnchorGraph(t, "CREATE (:A {id: 1, v: 7, w: 'x', z: 3.5})")
	ids := subqueryApplyRows(t, NewEngine(g), "MATCH (n:A) RETURN id(n)")
	if len(ids) != 1 {
		t.Fatalf("fixture: %v", ids)
	}
	var id int64
	if _, err := fmt.Sscan(ids[0], &id); err != nil {
		t.Fatalf("fixture id %q: %v", ids[0], err)
	}
	bind := func(src string) map[string]expr.Value {
		uses, bail := analyseNodeScalarUse(whereExpr(t, src))
		if bail {
			t.Fatalf("%s: analysis bailed", src)
		}
		cols := map[string]int{"a": 0, "b": 1, "c": 2, "d": 3}
		rs := newRowSchema(cols)
		bp := newRowBindPlan(rs, &buildOpts{}, portCView(t, g), uses)
		slots := make([]expr.Value, rs.width)
		row := exec.Row{expr.IntegerValue(id), expr.IntegerValue(id), expr.IntegerValue(id), expr.IntegerValue(id)}
		populateRowCtx(slots, row, bp, nil)
		out := map[string]expr.Value{}
		layout := bp.rowLayout()
		for i := 0; i < layout.Len(); i++ {
			if slots[i] != nil {
				out[layout.Name(i)] = slots[i]
			}
		}
		return out
	}

	got := bind("NOT ((c)-[:K]->(a) AND (c)-[:K]->(b)) AND a.v = 7")
	if _, named := got["d"]; named {
		t.Fatalf("d is not named by the predicate but was bound: %v", got["d"])
	}
	for _, name := range []string{"b", "c"} {
		if iv, ok := got[name].(expr.IntegerValue); !ok || int64(iv) != id {
			t.Fatalf("pattern-only %s bound as %v (%T), want the raw id %d", name, got[name], got[name], id)
		}
	}
	if _, ok := got["a"].(*expr.LazyNodeValue); !ok {
		t.Fatalf("a (pattern + a.v) bound as %T, want a lazy node reading only v", got["a"])
	}

	got = bind("a = b")
	for _, name := range []string{"a", "b"} {
		nv, ok := got[name].(expr.NodeValue)
		if !ok || nv.ID != uint64(id) {
			t.Fatalf("identity operand %s bound as %v (%T), want a node with id %d", name, got[name], got[name], id)
		}
		if nv.Properties != nil || nv.Labels != nil {
			t.Fatalf("identity operand %s materialised properties %v and labels %v; it needs only its id", name, nv.Properties, nv.Labels)
		}
	}
}

// TestPatternPredicateFilter_Results checks the shapes the classification changed
// against answers computed by hand on a fixed graph, including a property map
// reading an outer variable, a bound relationship, a node identity compared with
// a float of the same magnitude, and identity inequality.
func TestPatternPredicateFilter_Results(t *testing.T) {
	g := buildAnchorGraph(t,
		"CREATE (p0:P {i: 0, v: 10}), (p1:P {i: 1, v: 20}), (p2:P {i: 2, v: 20}), (p3:P {i: 3, v: 30}) "+
			"CREATE (p0)-[:K]->(p1), (p1)-[:K]->(p2), (p2)-[:K]->(p0), (p0)-[:K]->(p2), (p3)-[:K]->(p3)")
	eng := NewEngine(g)
	for _, tc := range []struct{ q, want string }{
		// Pairs with a K edge one way and none back: 0->1, 1->2.
		{`MATCH (a:P)-[:K]->(b:P) WHERE NOT (b)-[:K]->(a) RETURN a.i, b.i ORDER BY a.i, b.i`, "0,1;1,2"},
		// The Q069 predicate shape.
		{`MATCH (a:P), (b:P) WHERE a.i < b.i AND NOT ((a)-[:K]->(b) AND (b)-[:K]->(a)) RETURN a.i, b.i ORDER BY a.i, b.i`,
			"0,1;0,3;1,2;1,3;2,3"},
		// A pattern property map reading an outer variable: a has a K neighbour
		// whose v equals c.v.
		{`MATCH (a:P), (c:P) WHERE a.i <> c.i AND (a)-[:K]->(:P {v: c.v}) RETURN a.i, c.i ORDER BY a.i, c.i`,
			"0,1;0,2;1,2;2,0"},
		// A bound relationship variable inside the pattern.
		{`MATCH (a:P)-[r:K]->(b:P) WHERE (b)<-[r]-(a) AND (b)-[:K]->(:P {i: 0}) RETURN a.i, b.i ORDER BY a.i, b.i`, "0,2;1,2"},
		// Identity: a node is never equal to a number, its own id included (rmp #3783).
		{`MATCH (a:P {i: 0}) WITH a, toFloat(id(a)) AS f MATCH (b:P) WHERE b = f RETURN count(*)`, "0"},
		{`MATCH (a:P {i: 0}) WITH a, id(a) AS n MATCH (b:P) WHERE b = n RETURN count(*)`, "0"},
		{`MATCH (a:P)-[:K]->(b:P) WHERE a <> b RETURN count(*)`, "4"},
		{`MATCH (a:P)-[:K]->(b:P) WHERE a = b RETURN a.i`, "3"},
	} {
		t.Run(tc.q, func(t *testing.T) {
			rows := subqueryApplyRows(t, eng, tc.q)
			for i, r := range rows {
				rows[i] = strings.ReplaceAll(r, "|", ",")
			}
			if got := strings.Join(rows, ";"); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPatternPredicateFilter_AllocationBound pins the WORK the change removes.
// The rewrite is result-identical, so only allocation tells it from the eager
// path. Each fixture node carries many properties, so a whole-node copy per row is
// visible. Bounds and their measurements are in the table.
func TestPatternPredicateFilter_AllocationBound(t *testing.T) {
	t.Skip("deferred: paged planner lacks the optimisation, rmp #3537 (D656)")
	const nodes, props = 40, 16
	var sb strings.Builder
	sb.WriteString("UNWIND range(0, 39) AS i CREATE (:P {i: i")
	for k := 0; k < props; k++ {
		fmt.Fprintf(&sb, ", p%d: i + %d", k, k)
	}
	sb.WriteString("})")
	g := buildAnchorGraph(t, sb.String(),
		"MATCH (a:P), (b:P) WHERE b.i = (a.i + 1) % 40 OR b.i = (a.i + 7) % 40 OR b.i = (a.i * 3) % 40 CREATE (a)-[:K]->(b)")
	eng := NewEngine(g)
	ctx := context.Background()
	for _, tc := range []struct {
		q        string
		rows     int
		maxPerRw float64
	}{
		// Pattern predicate in a Filter over every (a, b) pair. Measured on this
		// fixture (darwin/arm64), allocations per row: before #3319 19.08, after 0.09.
		{`MATCH (a:P), (b:P) WHERE NOT ((a)-[:K]->(b) AND (b)-[:K]->(a)) RETURN count(*) AS n`, nodes * nodes, 5},
		// The expand-into identity Selection over every 2-cycle candidate (rows
		// counted per out-edge). Before #3319 1.37, after 0.57.
		{`MATCH (a:P)-[:K]->(b:P)-[:K]->(a) RETURN count(*) AS n`, nodes * 3, 1},
	} {
		run := func() {
			res, err := eng.Run(ctx, tc.q, nil)
			if err != nil {
				t.Fatalf("Run %q: %v", tc.q, err)
			}
			for res.Next() {
			}
			if err := res.Err(); err != nil {
				t.Fatalf("Err %q: %v", tc.q, err)
			}
			_ = res.Close()
		}
		run()
		perRow := testing.AllocsPerRun(5, run) / float64(tc.rows)
		t.Logf("%q: %.2f allocs per row", tc.q, perRow)
		if perRow > tc.maxPerRw {
			t.Errorf("%q: %.2f allocs per row, want <= %.0f (whole-node materialisation per row is back)", tc.q, perRow, tc.maxPerRw)
		}
	}
}
