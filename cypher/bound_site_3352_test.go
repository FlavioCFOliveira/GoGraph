package cypher

// bound_site_3352_test.go — rmp #3352: an evaluation site keeps a direct
// reference to its bound expression, and the typed row Filter path decides a
// Date property against a bound read from another node's property.
//
//   - COUNTER (site): a plan evaluated through evalRowPooled scans its
//     program's bound-expression entries once, on its first row, on the gated
//     and the ungated route; a fused projection scans once per item.
//   - COUNTER (typed bound): Q055's bound, `c2.signingDate <= c1.signingDate +
//     duration({days: 30})`, with its `c2.signingDate > c1.signingDate`
//     companion, decides every row of an outer-node × inner-node stream on the
//     typed path and computes the shifted bound once per outer node.
//   - EQUIVALENCE: every decided verdict of the typed path is the value the
//     boxed evaluator returns, over Dates, missing properties, values of other
//     kinds and operand cells that are not nodes; a raising operand is never
//     decided; through the engine, the bound selects what the same filter
//     selects when written so that no typed path applies.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestBoundSite_NoPerRowScan(t *testing.T) {
	const rows = 200
	e := boundExprParse(t, boundExprFilter)
	for _, gated := range []bool{true, false} {
		t.Run(fmt.Sprintf("gated=%v", gated), func(t *testing.T) {
			plan := boundExprPlan(gated, &buildOpts{})
			got, lookups := runBoundExprRows(t, plan, e, rows)
			if lookups != 0 {
				t.Fatalf("%d name lookups after the first row", lookups)
			}
			if n := plan.program().boundScans.Load(); n != 1 {
				t.Fatalf("%d scans of the bound-expression entries over %d rows, want 1", n, rows)
			}
			want, _ := runBoundExprRows(t, boundExprPlan(gated, &buildOpts{boundExprDisabled: true}), e, rows)
			if !slices.Equal(got, want) {
				t.Fatal("bound verdicts differ from the name-lookup verdicts")
			}
		})
	}
}

func TestBoundSite_FusedItemsScanOncePerItem(t *testing.T) {
	const rows = 100
	rs := newRowSchema(map[string]int{"a": 0, "b": 1, "x": 2, "y": 3})
	bopts := &buildOpts{scalarCols: map[string]struct{}{"a": {}, "b": {}, "x": {}, "y": {}}}
	texts := []string{"a + b", "x * 2 - y", boundExprFilter}
	items := make([]fusableProjItem, len(texts))
	for i, s := range texts {
		items[i] = fusableProjItem{expr: boundExprParse(t, s), idx: i}
	}
	b, fns := newProjRowBinder(nil, items, rs, nil, nil, funcs.DefaultRegistry, bopts)
	if b == nil || len(fns) != len(items) {
		t.Fatal("the items were not fused")
	}
	bopts.flushBindPlans()
	ref := newRowBindPlan(rs, &buildOpts{scalarCols: bopts.scalarCols, boundExprDisabled: true}, nil, nil)
	for r := range rows {
		row := boundExprRow(r)
		b.BindRow(row)
		for i, fn := range fns {
			got, err := fn(row)
			if err != nil {
				t.Fatalf("row %d item %d: %v", r, i, err)
			}
			want, err := evalRowPooled(items[i].expr, row, ref, nil, funcs.DefaultRegistry)
			if err != nil {
				t.Fatalf("row %d item %d by name: %v", r, i, err)
			}
			if got.String() != want.String() {
				t.Fatalf("row %d item %d: fused %v, by name %v", r, i, got, want)
			}
		}
		b.ReleaseRow()
	}
	if n := b.bp.program().boundScans.Load(); n != int64(len(items)) {
		t.Fatalf("%d scans of the bound-expression entries over %d rows, want one per item (%d)", n, rows, len(items))
	}
}

// nodeBoundGraph creates nodes :N {i, d} whose d is a Date (wide and narrow
// bags), absent, or of another kind, and returns them ordered by i.
func nodeBoundGraph(t *testing.T) (*lpg.Graph[string, float64], []graph.NodeID) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const fill = ", f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: 6, f7: 'dddd', f8: 8, f9: 'e'"
	for i, props := range []string{
		"d: date('2012-03-15')" + fill,
		"d: date('2013-01-31')" + fill,
		"d: date('2012-02-29')",
		"d: date('2012-03-25')" + fill,
		"x: 1" + fill,
		"d: '2012-06-01'",
		"d: localdatetime('2012-06-01T00:00')",
		"d: 15500",
	} {
		mustRun(t, eng, fmt.Sprintf("CREATE (:N {i: %d, %s})", i, props))
	}
	view := g.ReadAt(nil)
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	idx := func(id graph.NodeID) int64 {
		pv, _ := view.NodePropertyByID(id, "i")
		v, _ := pv.Int64()
		return v
	}
	slices.SortFunc(ids, func(a, b graph.NodeID) int { return int(idx(a) - idx(b)) })
	return g, ids
}

// nodeBoundHarness builds the row plan of a filter over the node columns
// (n, m) and its typed evaluator, or reports that the grammar rejected it.
func nodeBoundHarness(t *testing.T, view *lpg.ReadView[string, float64], pred ast.Expression, reg expr.FunctionRegistry) (*rowBindPlan, *rowTypedPredicate, bool) {
	t.Helper()
	bopts := &buildOpts{}
	rs := newRowSchema(copySchema(map[string]int{"n": 0, "m": 1}))
	scalarUse, bail := analyseNodeScalarUseFor(bopts, pred)
	if bail {
		t.Fatal("scalar-use analysis bailed")
	}
	bp := newRowBindPlan(rs, bopts, view, scalarUse)
	rp, ok := newRowTypedPredicate(pred, bp, nil, reg)
	return bp, rp, ok
}

func TestRowTypedPredicate_NodePropBound_MatchesBoxed(t *testing.T) {
	g, ids := nodeBoundGraph(t)
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	// The operand column holds every node, then cells that are not nodes.
	operands := make([]expr.Value, 0, 4+len(ids))
	operands = append(operands, nil, expr.Null, expr.StringValue("2012-01-01"), expr.IntegerValue(1<<40))
	for _, id := range ids {
		operands = append(operands, expr.IntegerValue(id))
	}
	rows := make([]exec.Row, 0, len(ids)*len(operands))
	for _, id := range ids {
		for _, c := range operands {
			rows = append(rows, exec.Row{expr.IntegerValue(id), c})
		}
	}
	// Decided at least: the four Date receivers and the receiver without d,
	// against every Date operand node.
	const minDecided = 5 * 4

	preds := make([]string, 0, 4*7+2)
	for _, op := range []string{"<", "<=", ">", ">="} {
		for _, bound := range []string{"m.d", "m.d + duration({days: 30})", "m.d - duration({months: 1, days: 3})", "m.d + duration('P10D')", "m.d + duration({months: $p})"} {
			preds = append(preds, "n.d "+op+" "+bound)
		}
		preds = append(preds, "m.d + duration({days: 30}) "+op+" n.d", "n.d "+op+" n.d - duration({days: 30})")
	}
	for _, op := range []string{"=", "<>"} {
		preds = append(preds, "n.d "+op+" m.d", "n.d "+op+" m.d + duration({days: 30})", "m.d - duration({days: 3}) "+op+" n.d")
	}
	preds = append(preds,
		"n.d > m.d AND n.d <= m.d + duration({days: 30})",
		"n.d >= m.d AND n.i < 3",
	)
	params := map[string]expr.Value{"p": expr.IntegerValue(2)}
	for _, src := range preds {
		t.Run(src, func(t *testing.T) {
			pred := wherePredicate(t, src)
			bopts := &buildOpts{}
			rs := newRowSchema(copySchema(map[string]int{"n": 0, "m": 1}))
			scalarUse, _ := analyseNodeScalarUseFor(bopts, pred)
			bp := newRowBindPlan(rs, bopts, view, scalarUse)
			rp, ok := newRowTypedPredicate(pred, bp, params, reg)
			if !ok {
				t.Fatal("typed grammar rejected the predicate")
			}
			decided := 0
			for i, row := range rows {
				got, isDecided := rp.eval(row)
				if !isDecided {
					continue
				}
				decided++
				want, err := evalRowPooled(pred, row, bp, params, reg)
				if err != nil {
					t.Fatalf("row %d: typed path decided %v where the boxed path raised %v", i, got, err)
				}
				if expr.IsNull(want) != expr.IsNull(got) || (!expr.IsNull(want) && want != got) {
					t.Fatalf("row %d (%v): typed %v, boxed %v", i, row, got, want)
				}
			}
			if decided < minDecided {
				t.Fatalf("typed path decided %d rows, want at least %d", decided, minDecided)
			}
		})
	}

	t.Run("raising operand", func(t *testing.T) {
		pred := wherePredicate(t, "n.d < m.d + duration(true)")
		bp, rp, ok := nodeBoundHarness(t, view, pred, reg)
		if !ok {
			t.Fatal("typed grammar rejected the predicate")
		}
		raised := false
		for i, row := range rows {
			if got, isDecided := rp.eval(row); isDecided {
				t.Fatalf("row %d: decided %v over a raising operand", i, got)
			}
			if _, err := evalRowPooled(pred, row, bp, nil, reg); err != nil {
				raised = true
			}
		}
		if !raised {
			t.Fatal("the boxed path never raised: the case does not test a raising operand")
		}
	})

	userReg := newNowAwareRegistry(funcs.NewRegistry(), time.Unix(0, 0))
	for _, tc := range []struct {
		pred string
		reg  expr.FunctionRegistry
	}{
		{"n.d < m.d + duration({days: n.i})", reg},    // argument read from the row
		{"n.d < m.d + date('2012-01-01')", reg},       // not duration()
		{"n.d < m.d + duration({days: 30})", userReg}, // user registry
		{"n.d < m.d.x", reg},                          // not a property of a variable
	} {
		t.Run("not typed: "+tc.pred, func(t *testing.T) {
			if _, _, ok := nodeBoundHarness(t, view, wherePredicate(t, tc.pred), tc.reg); ok {
				t.Fatalf("typed grammar accepted %q", tc.pred)
			}
		})
	}
}

// TestRowTypedPredicate_NodePropBoundOncePerOuterNode is the counter test of
// rmp #3352 on Q055's bound: outer nodes × inner nodes, the outer node
// repeated across its inner rows as an UNWIND over a collected list emits it.
func TestRowTypedPredicate_NodePropBoundOncePerOuterNode(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const nodes = 24
	mustRun(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS j CREATE (:C {j: j, signingDate: date('2012-01-01') + duration({days: j * 13}), "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})", nodes))
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	pred := wherePredicate(t, "c2.signingDate > c1.signingDate AND c2.signingDate <= c1.signingDate + duration({days: 30})")
	bopts := &buildOpts{}
	rs := newRowSchema(copySchema(map[string]int{"c1": 0, "c2": 1}))
	scalarUse, _ := analyseNodeScalarUseFor(bopts, pred)
	bp := newRowBindPlan(rs, bopts, view, scalarUse)
	rp, ok := newRowTypedPredicate(pred, bp, nil, reg)
	if !ok {
		t.Fatal("typed grammar rejected Q055's bound")
	}

	kept := 0
	for _, c1 := range ids {
		for _, c2 := range ids {
			row := exec.Row{expr.IntegerValue(c1), expr.IntegerValue(c2)}
			got, decided := rp.eval(row)
			if !decided {
				t.Fatalf("outer %d inner %d: undecided; the boxed evaluator would run", c1, c2)
			}
			want, err := evalRowPooled(pred, row, bp, nil, reg)
			if err != nil || want != got {
				t.Fatalf("outer %d inner %d: typed %v, boxed %v (%v)", c1, c2, got, want, err)
			}
			if expr.IsTruthy(got) {
				kept++
			}
		}
	}
	if kept == 0 || kept == nodes*nodes {
		t.Fatalf("kept %d of %d rows: the fixture does not discriminate", kept, nodes*nodes)
	}
	if n := rp.boundEvals.Load(); n != nodes {
		t.Fatalf("bound evaluated %d times over %d outer nodes, want once per outer node", n, nodes)
	}
	// The receiver and the operand node are each resolved once per row, and
	// each read key is binary-searched once, on the first row.
	if n := len(rp.own.reads.groups); n != 2 {
		t.Fatalf("%d receiver groups, want 2 (c1 and c2)", n)
	}
	if n := rp.own.reads.resolves(); n != 2*nodes*nodes {
		t.Fatalf("%d bag resolutions over %d rows, want 2 per row", n, nodes*nodes)
	}
	for i := range rp.own.reads.groups {
		gr := &rp.own.reads.groups[i]
		if s := gr.hint.Searches; s != len(gr.keys) {
			t.Fatalf("group %d: %d searches of %d keys, want one per key", i, s, len(gr.keys))
		}
	}
	row := exec.Row{expr.IntegerValue(ids[3]), expr.IntegerValue(ids[4])}
	rp.eval(row)
	if n := testing.AllocsPerRun(100, func() { rp.eval(row) }); n != 0 {
		t.Fatalf("a decided row allocates %v", n)
	}
}

// TestFilterNodePropBound_MatchesReference is Q055's pairing and bound through
// the engine: the bound selects exactly what the same filter selects when
// written so that no typed path applies, over Dates, missing values and stored
// values of other kinds.
func TestFilterNodePropBound_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	mustRun(t, eng, "UNWIND range(0, 3) AS i CREATE (:Entity {key: i})")
	mustRun(t, eng, "MATCH (e:Entity) UNWIND range(0, 11) AS j "+
		"CREATE (:Contract {id: e.key * 100 + j, f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, "+
		"signingDate: date('2012-01-31') + duration({days: (e.key * 41 + j * 9) % 90})})-[:AWARDED_BY]->(e)")
	mustRun(t, eng, "MATCH (e:Entity) CREATE (:Contract {id: e.key * 100 + 90})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 91, signingDate: '2012-02-01'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 92, signingDate: localdatetime('2012-02-01T00:00')})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 93, signingDate: 15500})-[:AWARDED_BY]->(e)")
	const head = "MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WITH b, collect(c) AS cs " +
		"UNWIND cs AS c1 UNWIND cs AS c2 WITH b, c1, c2 "
	const tail = " RETURN c1.id AS a, c2.id AS z ORDER BY a, z"
	for _, tc := range []struct{ fast, ref string }{
		{
			"WHERE c2.signingDate > c1.signingDate AND c2.signingDate <= c1.signingDate + duration({days: 30})",
			"WHERE (c2.signingDate > c1.signingDate) = true AND (c2.signingDate <= c1.signingDate + duration({days: 30})) = true",
		},
		{
			"WHERE (c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.f6 > c1.f6)) " +
				"AND c2.signingDate <= c1.signingDate + duration({days: 30})",
			"WHERE ((c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.f6 > c1.f6)) " +
				"AND c2.signingDate <= c1.signingDate + duration({days: 30})) = true",
		},
		{
			"WHERE c1.signingDate - duration({days: 10}) < c2.signingDate",
			"WHERE (c1.signingDate - duration({days: 10}) < c2.signingDate) = true",
		},
	} {
		fast := runRows(t, eng, head+tc.fast+tail)
		ref := runRows(t, eng, head+tc.ref+tail)
		if !slices.Equal(fast, ref) {
			t.Fatalf("%s selects %d rows %v, the reference selects %d rows %v", tc.fast, len(fast), fast, len(ref), ref)
		}
		if len(fast) == 0 || len(fast) == 4*16*16 {
			t.Fatalf("%s selects %d rows: the fixture does not discriminate", tc.fast, len(fast))
		}
	}
}
