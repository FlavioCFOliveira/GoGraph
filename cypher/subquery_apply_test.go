package cypher

// subquery_apply_test.go — gates for the projection-position subquery lift (rmp
// #3197) and for the scalar-use analysis of subquery bodies (rmp #3198).
//
// Layer: short. Engines and graphs are local, so the suite is goleak-clean
// (enforced by TestMain in testmain_test.go).
//
// THE DIFFERENTIAL ORACLE. One COUNT { } / EXISTS { } occurrence is spelled three
// ways that must agree on every graph:
//
//   - LIFTED: the occurrence is the whole projection item, so it is planned as a
//     subqueryApply (rmp #3197);
//   - GATED: the occurrence is nested (`+ 0`, `OR false`), so it stays on the
//     expression evaluator, whose row context the #3198 analysis now gates;
//   - EAGER: the nested occurrence sits beside a list comprehension, which the
//     analysis still bails on, so the evaluator gets the fully materialised row
//     context every subquery got before #3198.
//
// EAGER is the pre-change behaviour of both other spellings, so agreement of all
// three over randomised graphs is the evidence that neither change moves a result
// multiset.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// subqueryApplyRows runs q on the read path and returns its rows rendered and
// sorted, so two spellings compare as multisets.
func subqueryApplyRows(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	res, err := e.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	var out []string
	for res.Next() {
		cols := make([]string, len(res.Columns()))
		for i := range cols {
			if v := res.ValueAt(i); v != nil {
				cols[i] = v.String()
			}
		}
		out = append(out, strings.Join(cols, "|"))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err(%q): %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Close(%q): %v", q, err)
	}
	slices.Sort(out)
	return out
}

// randomSubqueryGraph seeds a small labelled multigraph: nodes of label A or B
// (some both), an integer v on most nodes, and K / L relationships with an
// integer w, self-loops and parallel edges included.
func randomSubqueryGraph(t *testing.T, seed uint64) *Engine {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // a reproducible fixture, not a secret
	const nodes = 12
	var b strings.Builder
	b.WriteString("CREATE ")
	for i := range nodes {
		if i > 0 {
			b.WriteString(", ")
		}
		label := []string{":A", ":B", ":A:B"}[r.IntN(3)]
		if r.IntN(5) == 0 {
			fmt.Fprintf(&b, "(n%d%s {id: %d})", i, label, i)
		} else {
			fmt.Fprintf(&b, "(n%d%s {id: %d, v: %d})", i, label, i, r.IntN(5))
		}
	}
	for range 28 {
		fmt.Fprintf(&b, ", (n%d)-[:%s {w: %d}]->(n%d)",
			r.IntN(nodes), []string{"K", "L"}[r.IntN(2)], r.IntN(4), r.IntN(nodes))
	}
	g := buildAnchorGraph(t, b.String())
	return NewEngine(g)
}

// TestSubqueryApply_DifferentialAgainstTheEvaluator is the result-identity gate
// for both changes. Each case asserts, per graph seed, that the LIFTED, GATED and
// EAGER spellings return the same row multiset, and that the lift fired for the
// LIFTED spelling only (or for none, when the case is adjacency-answerable).
func TestSubqueryApply_DifferentialAgainstTheEvaluator(t *testing.T) {
	t.Parallel()
	if !InOwnProcess(t) {
		return
	}
	type outerShape struct {
		name, match, keys string
		bodies            []string
	}
	common := []string{
		"MATCH (n)-[:K]->(m) WHERE m.v >= 2",
		"MATCH (n)-[:K]->(m)-[:L]->(x)",
		"MATCH (n)-->(m) RETURN m.v AS v LIMIT 2",
		"MATCH (n)-[:K]->(m) WHERE m.v > n.v",
		"MATCH (m:B) WHERE m.v = n.v",
		"MATCH (n)-[:K]->(m) RETURN DISTINCT m.v AS v",
		"MATCH (n)-->(m) WHERE EXISTS { (m)-[:L]->() }",
		"MATCH (m) WHERE m = n",
		"MATCH (n)-[:K]->(m) RETURN count(*) AS c",
	}
	shapes := []outerShape{
		{name: "node", match: "MATCH (n:A)", keys: "n.id", bodies: common},
		{name: "edge", match: "MATCH (n:A)-[r:K]->(o)", keys: "n.id, o.id, r.w", bodies: append(slices.Clone(common),
			"MATCH (o)-[:L]->(m) WHERE m <> n",
			"MATCH (n)-[s:K]->(m) WHERE s.w > r.w",
			// rmp #3202: the body reads the outer relationship as an entity.
			"MATCH (o)-[s]->(m) WHERE type(s) = type(r)",
			"MATCH (x)-[s]->(m) WHERE s = r",
		)},
		{name: "optional", match: "MATCH (n) OPTIONAL MATCH (n)-[:L]->(o:B)", keys: "n.id, o.id", bodies: append(slices.Clone(common),
			"MATCH (o)-[:K]->(m) WHERE m.v >= 0",
		)},
		{name: "with", match: "MATCH (n:A) WITH n, n.v AS v", keys: "n.id, v", bodies: append(slices.Clone(common),
			"MATCH (n)-->(m) WHERE m.v = v",
		)},
		{name: "path", match: "MATCH p = (n:A)-[:K]->(o)", keys: "n.id, o.id", bodies: append(slices.Clone(common),
			"MATCH (m) WHERE m IN nodes(p)",
		)},
	}
	for seed := range uint64(6) {
		e := randomSubqueryGraph(t, seed+1)
		for _, sh := range shapes {
			for _, body := range sh.bodies {
				for _, kind := range []string{"COUNT", "EXISTS"} {
					sub := kind + " { " + body + " }"
					var lifted, gated, eager string
					if kind == "COUNT" {
						lifted = sub + " AS c"
						gated = sub + " + 0 AS c"
						eager = sub + " + size([q IN [0] | q]) - 1 AS c"
					} else {
						lifted = sub + " AS c"
						gated = "(" + sub + " OR false) AS c"
						eager = "(" + sub + " OR size([q IN [0] | q]) = 0) AS c"
					}
					prefix := sh.match + " RETURN " + sh.keys + ", "
					name := fmt.Sprintf("seed%d/%s/%s/%s", seed, sh.name, kind, body)
					t.Run(name, func(t *testing.T) {
						before := subqueryApplyBuildCount.Load()
						gotLifted := subqueryApplyRows(t, e, prefix+lifted)
						if subqueryApplyBuildCount.Load() == before {
							t.Fatalf("%q did not lift its subquery into a subqueryApply", prefix+lifted)
						}
						before = subqueryApplyBuildCount.Load()
						gotGated := subqueryApplyRows(t, e, prefix+gated)
						gotEager := subqueryApplyRows(t, e, prefix+eager)
						if subqueryApplyBuildCount.Load() != before {
							t.Fatalf("a nested subquery occurrence was lifted; only a whole item may be")
						}
						if !slices.Equal(gotLifted, gotEager) {
							t.Fatalf("LIFTED and EAGER disagree for %s\nlifted: %v\neager:  %v", sub, gotLifted, gotEager)
						}
						if !slices.Equal(gotGated, gotEager) {
							t.Fatalf("GATED and EAGER disagree for %s\ngated: %v\neager: %v", sub, gotGated, gotEager)
						}
					})
				}
			}
		}
	}
}

// TestSubqueryApply_AdjacencyFastPathsAreNotLifted pins the AC that the degree
// rewrite (rmp #2232) and the labelled-hop count (rmp #2235) still answer their
// shapes: the lift declines them, and their own counters move.
func TestSubqueryApply_AdjacencyFastPathsAreNotLifted(t *testing.T) {
	e := randomSubqueryGraph(t, 42)
	for _, tc := range []struct {
		name, q string
		counter func() uint64
	}{
		{"degree_count", "MATCH (n:A) RETURN COUNT { (n)-[:K]->() } AS c", degreeRewriteCount.Load},
		{"degree_exists", "MATCH (n:A) RETURN EXISTS { (n)-[:K]->() } AS c", degreeRewriteCount.Load},
		{"labelled_hop_count", "MATCH (n:A) RETURN COUNT { (n)-[:K]->(:B) } AS c", labelledHopRewriteCount.Load},
		{"labelled_hop_exists", "MATCH (n:A) RETURN EXISTS { (n)-[:K]->(:B) } AS c", labelledHopRewriteCount.Load},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liftBefore, fastBefore := subqueryApplyBuildCount.Load(), tc.counter()
			_ = subqueryApplyRows(t, e, tc.q)
			if n := subqueryApplyBuildCount.Load() - liftBefore; n != 0 {
				t.Fatalf("%q was lifted %d time(s); an adjacency-answerable subquery must stay on its fast path", tc.q, n)
			}
			if tc.counter() == fastBefore {
				t.Fatalf("%q did not take its adjacency fast path", tc.q)
			}
		})
	}
}

// TestSubqueryApply_UnionBodyIsNotLifted pins that a UNION body, which the
// evaluator drives branch by branch, keeps that path and its answer.
func TestSubqueryApply_UnionBodyIsNotLifted(t *testing.T) {
	e := randomSubqueryGraph(t, 7)
	q := "MATCH (n:A) RETURN n.id, COUNT { MATCH (n)-[:K]->(m) RETURN m UNION MATCH (n)-[:L]->(m) RETURN m } AS c"
	before := subqueryApplyBuildCount.Load()
	got := subqueryApplyRows(t, e, q)
	if subqueryApplyBuildCount.Load() != before {
		t.Fatalf("a UNION body was lifted")
	}
	want := subqueryApplyRows(t, e, strings.Replace(q, " AS c", " + 0 AS c", 1))
	if !slices.Equal(got, want) {
		t.Fatalf("UNION body: %v, want %v", got, want)
	}
}

// returnItemExpr parses `RETURN <src> AS x` and returns the item's expression.
func returnItemExpr(t *testing.T, src string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("MATCH (n), (o) RETURN " + src + " AS x")
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	single, ok := q.(*ast.SingleQuery)
	if !ok || single.Return == nil || len(single.Return.Projection.Items) != 1 {
		t.Fatalf("parse %q: unexpected shape %T", src, q)
	}
	return single.Return.Projection.Items[0].Expr
}

// TestScalarUse_SubqueryBodyClassification pins the #3198 analysis per body shape.
func TestScalarUse_SubqueryBodyClassification(t *testing.T) {
	t.Parallel()
	type want struct {
		bail                        bool
		wholeNode, nodeRef, hasKeys bool
	}
	for _, tc := range []struct {
		name, src string
		want      want
	}{
		// The benchmark's shape: n is read only as a correlated pattern element.
		{"identity_pattern", "COUNT { MATCH (n)-[:K]->(m:P) WHERE m.age >= 0 }", want{wholeNode: true, nodeRef: true}},
		{"identity_property", "EXISTS { MATCH (m) WHERE m.v = n.v }", want{wholeNode: true, nodeRef: true}},
		// ENTITY reads: the bare variable is compared or returned.
		{"entity_equality", "COUNT { MATCH (m) WHERE m = n }", want{wholeNode: true}},
		{"entity_returned", "COLLECT { MATCH (n)-[:K]->(m) RETURN n }", want{wholeNode: true}},
		{"entity_function_arg", "COUNT { MATCH (m) WHERE id(m) = id(n) }", want{wholeNode: true}},
		// A scalar need outside the subquery keeps the lazy path: no full load.
		{"mixed_scalar", "n.v + COUNT { MATCH (n)-->(m) }", want{hasKeys: true}},
		// A wildcard projects every variable in scope without naming one.
		{"star_return", "COUNT { MATCH (n)-->(m) RETURN * }", want{bail: true}},
		{"star_with", "COUNT { MATCH (n)-->(m) WITH * RETURN m }", want{bail: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uses, bail := analyseNodeScalarUse(returnItemExpr(t, tc.src))
			if bail != tc.want.bail {
				t.Fatalf("bailout = %v, want %v", bail, tc.want.bail)
			}
			if bail {
				return
			}
			u, ok := uses["n"]
			if !ok {
				t.Fatalf("no use recorded for n; a gated context would omit the correlated variable")
			}
			got := want{wholeNode: u.needsWholeNode, nodeRef: u.nodeRefOnly, hasKeys: len(u.keys) > 0}
			if got != tc.want {
				t.Fatalf("use of n = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestScalarUse_SubqueryEntityReadIsFullyLoaded is the #3198 AC: an outer variable
// the subquery body reads as an ENTITY is bound as the complete node, while one
// it reads only for identity is bound as its raw id. Both run through the real
// binding path, [populateRowCtx], under the analysis' own uses.
func TestScalarUse_SubqueryEntityReadIsFullyLoaded(t *testing.T) {
	t.Parallel()
	g := buildAnchorGraph(t, "CREATE (:A {id: 1, v: 7})")
	ids := subqueryApplyRows(t, NewEngine(g), "MATCH (n:A) RETURN id(n)")
	if len(ids) != 1 {
		t.Fatalf("fixture: %v", ids)
	}
	var id int64
	if _, err := fmt.Sscan(ids[0], &id); err != nil {
		t.Fatalf("fixture id %q: %v", ids[0], err)
	}
	bind := func(src string) expr.Value {
		uses, bail := analyseNodeScalarUse(returnItemExpr(t, src))
		if bail {
			t.Fatalf("%s: analysis bailed", src)
		}
		rs := newRowSchema(map[string]int{"n": 0})
		bp := newRowBindPlan(rs, &buildOpts{}, portCView(t, g), uses)
		slots := make([]expr.Value, rs.width)
		populateRowCtx(slots, exec.Row{expr.IntegerValue(id)}, bp, nil)
		return slots[0]
	}

	entity := bind("COUNT { MATCH (m) WHERE m = n }")
	nv, ok := entity.(expr.NodeValue)
	if !ok {
		t.Fatalf("entity read bound n as %T, want a fully loaded expr.NodeValue", entity)
	}
	if v, ok := nv.Properties["v"]; !ok || v.String() != "7" || !slices.Contains(nv.Labels, "A") {
		t.Fatalf("entity read bound a partial node %v; want every property and label", nv)
	}

	ref := bind("COUNT { MATCH (n)-[:K]->(m) WHERE m.v >= 0 }")
	if iv, ok := ref.(expr.IntegerValue); !ok || int64(iv) != id {
		t.Fatalf("identity read bound n as %v (%T), want the raw id %d", ref, ref, id)
	}
}

// TestProjectionFusion_NodeRefOnlyIsConjunctive pins that a fused projection
// context binds a raw id only when every item reads the variable as a reference.
func TestProjectionFusion_NodeRefOnlyIsConjunctive(t *testing.T) {
	t.Parallel()
	ref := map[string]*nodeScalarUse{"n": {needsWholeNode: true, nodeRefOnly: true}}
	whole := map[string]*nodeScalarUse{"n": {needsWholeNode: true}}
	for _, tc := range []struct {
		name  string
		items []fusableProjItem
		want  bool
	}{
		{"both_ref", []fusableProjItem{{use: ref}, {use: ref}}, true},
		{"ref_then_whole", []fusableProjItem{{use: ref}, {use: whole}}, false},
		{"whole_then_ref", []fusableProjItem{{use: whole}, {use: ref}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, ok := unionNodeScalarUses(tc.items)
			if !ok || u == nil {
				t.Fatalf("union refused")
			}
			if got := u["n"].nodeRefOnly; got != tc.want {
				t.Fatalf("nodeRefOnly = %v, want %v", got, tc.want)
			}
		})
	}
}
