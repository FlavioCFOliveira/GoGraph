package cypher

// bound_site_3352_test.go — rmp #3352: an evaluation site keeps a direct
// reference to its bound expression, and the typed row Filter path decides a
// Date property against a bound read from another node's property.
//
//   - COUNTER (site): a plan evaluated through evalRowPooled scans its
//     program's bound-expression entries once, on its first row, on the gated
//     and the ungated route; a fused projection scans once per item.
//   - EQUIVALENCE: through the engine, Q055's bound selects what the same
//     filter selects when written so that no typed path applies.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func TestBoundSite_NoPerRowScan(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	const rows = 100
	rs := newRowSchema(map[string]int{"a": 0, "b": 1, "x": 2, "y": 3})
	bopts := &buildOpts{scalarCols: map[string]struct{}{"a": {}, "b": {}, "x": {}, "y": {}}}
	texts := []string{"a + b", "x * 2 - y", boundExprFilter}
	items := make([]fusableProjItem, len(texts))
	for i, s := range texts {
		items[i] = fusableProjItem{expr: boundExprParse(t, s), idx: i}
	}
	b := newProjRowBinder(nil, items, rs, nil, nil, funcs.DefaultRegistry, bopts)
	fns := fusedItemFuncs(b)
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

// The row-plan tests of the typed node-property bound
// (TestRowTypedPredicate_NodePropBound_MatchesBoxed and
// TestRowTypedPredicate_NodePropBoundOncePerOuterNode) were deleted while the
// typed row predicate was off on the paged engine; the engine-level reference
// test below and typed_row_filter_4193_test.go exercise the bound.

// TestFilterNodePropBound_MatchesReference is Q055's pairing and bound through
// the engine: the bound selects exactly what the same filter selects when
// written so that no typed path applies, over Dates, missing values and stored
// values of other kinds.
func TestFilterNodePropBound_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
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
		// A date of another kind takes no duration (rmp #3920), so only c2 has them all.
		"UNWIND cs AS c1 WITH b, cs, c1 WHERE c1.id % 100 <= 90 UNWIND cs AS c2 WITH b, c1, c2 "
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
