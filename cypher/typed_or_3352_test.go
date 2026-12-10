package cypher

// typed_or_3352_test.go — rmp #3352: the typed row grammar decides Q055's whole
// burst filter: a disjunction (Kleene OR), `=`/`<>` against a row-bound Date,
// and a scalar comparison between two node properties.
//
//   - EQUIVALENCE: every decided verdict — TRUE, FALSE and NULL kept apart — is
//     the value the boxed evaluator returns, over OR / AND combinations with
//     absent properties, values of every scalar kind, kind mismatches, NaN,
//     temporals other than Date and operand cells that are not nodes; a
//     predicate with NOT or XOR, or with an operand outside the grammar, is not
//     typed; a disjunct whose boxed evaluation raises is never decided.
//   - COUNTER: Q055's filter decides every row of an outer-node × inner-node
//     stream on the typed path, resolving each of the two nodes once per row
//     and computing the shifted bound once per run of one outer Date. Before
//     #3352 the grammar rejected the filter, so every row was boxed.
//   - ENGINE: through the engine, Q055's filter and NOT / AND / OR variants of
//     it select exactly what the same filter selects when written so that no
//     typed path applies.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// q055Filter3352 is Q055's burst filter over (c1, c2), contractId a string.
const q055Filter3352 = "(c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId)) " +
	"AND c2.signingDate <= c1.signingDate + duration({days: 30})"

// orGraph3352 creates nodes :N whose keys k, s, d, f, b and cid hold values
// of the expected kind, of another kind, NaN, or nothing, and returns them in
// creation order.
func orGraph3352(t *testing.T) (*lpg.Graph[string, float64], []graph.NodeID) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const fill = ", f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: 6, f7: 'dddd', f8: 8, f9: 'e'"
	for i, props := range []string{
		"k: 1, s: 'a', d: date('2012-03-15'), f: 1.5, b: true, cid: 'C-01'" + fill,
		"k: 2, s: 'b', d: date('2012-03-15'), f: 2.5, b: false, cid: 'C-02'",
		"k: 1, s: 'a', d: date('2013-01-01'), f: 0.0 / 0.0, b: false, cid: 'C-00'" + fill,
		"k: '1', s: 5, d: '2012-03-15', f: 1, b: 'true', cid: 7",
		"x: 0" + fill,
		"k: 1.0, s: 'a', d: localdatetime('2012-03-15T00:00'), f: 1.5, b: true, cid: 'C-01'",
		"k: 3, s: 'c', d: date('2012-03-16'), f: 2.5, b: true, cid: 'C-03'" + fill,
	} {
		mustRun(t, eng, fmt.Sprintf("CREATE (:N:L%d {i: %d, %s})", i%2, i, props))
	}
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	view := g.ReadAt(nil)
	idx := func(id graph.NodeID) int64 {
		pv, _ := view.NodePropertyByID(id, "i")
		v, _ := pv.Int64()
		return v
	}
	slices.SortFunc(ids, func(a, b graph.NodeID) int { return int(idx(a) - idx(b)) })
	return g, ids
}

func TestRowTypedPredicate_OrAndNot_MatchesBoxed(t *testing.T) {
	g, ids := orGraph3352(t)
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	// m holds every node, then cells that are not nodes.
	operands := make([]expr.Value, 0, 3+len(ids))
	operands = append(operands, nil, expr.Null, expr.StringValue("x"))
	for _, id := range ids {
		operands = append(operands, expr.IntegerValue(id))
	}
	rows := make([]exec.Row, 0, len(ids)*len(operands))
	for _, id := range ids {
		for _, c := range operands {
			rows = append(rows, exec.Row{expr.IntegerValue(id), c})
		}
	}

	seen := map[triState]bool{}
	for _, src := range []string{
		"n.k > m.k OR n.s = m.s",
		"n.k = 1 OR m.k = 1",
		"n.missing = m.k OR n.k = 2",
		"n.missing = m.k OR n.missing > 0",
		"n.d > m.d OR (n.d = m.d AND n.cid > m.cid)",
		"(n.d > m.d OR (n.d = m.d AND n.cid > m.cid)) AND n.d <= m.d + duration({days: 30})",
		"n.d <> m.d OR n.d = m.d - duration({days: 1})",
		"n.f < m.f OR n.b = m.b",
		"n.f = m.f OR n.f <> m.f",
		"n.b > m.b OR n.k <> m.k",
		"n.s >= m.s AND n.k <= m.k OR n.missing > 0",
		"(n.k = 1 OR n.k = 2) AND (m.k = 1 OR m.missing = 1)",
		"n.k IN [1, 2] OR n:L1 OR m.s STARTS WITH 'a'",
		"n.k = m.k OR n.k = m.k",
		"n.cid = m.cid OR n.cid < m.cid OR n.cid > m.cid",
	} {
		t.Run(src, func(t *testing.T) {
			pred := wherePredicate(t, src)
			bp, rp, ok := nodeBoundHarness(t, view, pred, reg)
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
				want, err := evalRowPooled(pred, row, bp, nil, reg)
				if err != nil {
					t.Fatalf("row %d: typed path decided %v where the boxed path raised %v", i, got, err)
				}
				if expr.IsNull(want) != expr.IsNull(got) || (!expr.IsNull(want) && want != got) {
					t.Fatalf("row %d (%v): typed %v, boxed %v", i, row, got, want)
				}
				seen[triOf(got, true)] = true
				if _, isNode := row[1].(expr.IntegerValue); !isNode {
					t.Fatalf("row %d: decided %v over an operand cell that is not a node", i, got)
				}
			}
			if decided == 0 {
				t.Fatal("the typed path decided no row")
			}
		})
	}
	for _, v := range []triState{triTrue, triFalse, triNull} {
		if !seen[v] {
			t.Fatalf("no predicate was decided %v: the fixture does not cover the three truth values", v)
		}
	}

	t.Run("raising disjunct", func(t *testing.T) {
		pred := wherePredicate(t, "n.k = 1 OR n.d < m.d + duration(true)")
		bp, rp, ok := nodeBoundHarness(t, view, pred, reg)
		if !ok {
			t.Fatal("typed grammar rejected the predicate")
		}
		raised := false
		for i, row := range rows {
			if got, isDecided := rp.eval(row); isDecided {
				t.Fatalf("row %d: decided %v over a raising disjunct", i, got)
			}
			if _, err := evalRowPooled(pred, row, bp, nil, reg); err != nil {
				raised = true
			}
		}
		if !raised {
			t.Fatal("the boxed path never raised: the case does not test a raising disjunct")
		}
	})

	for _, src := range []string{
		"NOT (n.k > m.k OR n.s = m.s)",
		"n.k > m.k OR NOT n.s = m.s",
		"NOT n.d = m.d AND n.k = 1",
		"n.k > m.k XOR n.s = m.s",
		"n.k + 1 > m.k OR n.k = 1",
		"n.k > m.k OR n.s = m",
		"n.d = m.d + date('2012-01-01') OR n.k = 1",
	} {
		t.Run("not typed: "+src, func(t *testing.T) {
			if _, _, ok := nodeBoundHarness(t, view, wherePredicate(t, src), reg); ok {
				t.Fatalf("typed grammar accepted %q", src)
			}
		})
	}
}

// TestRowTypedPredicate_OrNotInChunkGrammar pins that the chunk evaluator,
// whose verdict does not carry NULL, never parses the row-only shapes.
func TestRowTypedPredicate_OrNotInChunkGrammar(t *testing.T) {
	schema := map[string]int{"n": 0, "m": 1}
	for _, src := range []string{"n.k = 1 OR n.k = 2", "n.k > m.k", "n.d = m.d"} {
		if _, ok := parseTypedPredicate(wherePredicate(t, src), schema, nil, funcs.DefaultRegistry, &buildOpts{}, true, false); ok {
			t.Fatalf("chunk grammar accepted %q", src)
		}
	}
}

// TestRowTypedPredicate_Q055EveryRowDecided is the counter test of rmp #3352
// on Q055's whole filter: outer nodes × inner nodes, the outer node repeated
// across its inner rows as an UNWIND over a collected list emits it. Signing
// dates collide, so the tie-break disjunct decides rows too.
func TestRowTypedPredicate_Q055EveryRowDecided(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const nodes = 24
	mustRun(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS j CREATE (:C {j: j, signingDate: date('2012-01-01') + duration({days: (j %% 8) * 13}), "+
		"contractId: 'C-' + toString(100 - j), f6: j, f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f7: 'dddd', f8: 8, f9: 'e'})", nodes))
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	// The shifted bound is computed once per run of rows whose outer Date
	// repeats: once per outer node whose Date differs from the previous one's.
	wantBound := 0
	prev := int64(-1 << 62)
	for _, id := range ids {
		sv, _ := view.NodePropertyScalarByID(id, "signingDate")
		d, ok := scalarseam.DateDays(sv)
		if !ok {
			t.Fatal("fixture signingDate is not a Date")
		}
		if d != prev {
			wantBound++
		}
		prev = d
	}

	for _, src := range []string{q055Filter3352, // contractId: a string, as in portal-base
		"(c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.f6 > c1.f6)) " +
			"AND c2.signingDate <= c1.signingDate + duration({days: 30})", // BenchmarkQ055Shape3343's integer key
	} {
		t.Run(src, func(t *testing.T) {
			pred := wherePredicate(t, src)
			bopts := &buildOpts{}
			rs := newRowSchema(copySchema(map[string]int{"c1": 0, "c2": 1}))
			scalarUse, _ := analyseNodeScalarUseFor(bopts, pred)
			bp := newRowBindPlan(rs, bopts, view, scalarUse)
			rp, ok := newRowTypedPredicate(pred, bp, nil, reg)
			if !ok {
				t.Fatal("typed grammar rejected Q055's filter: every row would be boxed")
			}
			kept, ties := 0, 0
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
						a, _ := view.NodePropertyScalarByID(c1, "signingDate")
						b, _ := view.NodePropertyScalarByID(c2, "signingDate")
						if a == b {
							ties++
						}
					}
				}
			}
			if kept == 0 || kept == nodes*nodes {
				t.Fatalf("kept %d of %d rows: the fixture does not discriminate", kept, nodes*nodes)
			}
			if ties == 0 {
				t.Fatal("no row was kept by the tie-break disjunct: the fixture does not exercise it")
			}
			if n := len(rp.own.reads.groups); n != 2 {
				t.Fatalf("%d receiver groups, want 2 (c1 and c2)", n)
			}
			if n := rp.own.reads.resolves(); n != 2*nodes*nodes {
				t.Fatalf("%d bag resolutions over %d rows, want 2 per row", n, nodes*nodes)
			}
			if n := rp.boundEvals.Load(); n != int64(wantBound) {
				t.Fatalf("bound evaluated %d times, want once per run of one outer Date (%d)", n, wantBound)
			}
			row := exec.Row{expr.IntegerValue(ids[3]), expr.IntegerValue(ids[11])}
			rp.eval(row)
			if n := testing.AllocsPerRun(100, func() { rp.eval(row) }); n != 0 {
				t.Fatalf("a decided row allocates %v", n)
			}
		})
	}
}

// TestFilterTypedOr_MatchesReference is Q055's pairing through the engine with
// its whole filter and NOT / AND / OR variants of it, over colliding Dates,
// string, integer, missing and mismatched contract ids, missing Dates and
// Dates of another kind: each selects exactly what it selects when written so
// that no typed path applies.
func TestFilterTypedOr_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	mustRun(t, eng, "UNWIND range(0, 3) AS i CREATE (:Entity {key: i})")
	mustRun(t, eng, "MATCH (e:Entity) UNWIND range(0, 11) AS j "+
		"CREATE (:Contract {id: e.key * 100 + j, contractId: 'C-' + toString((e.key * 7 + j * 5) % 13), f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j % 5, f7: 'dddd', f8: 8, "+
		"signingDate: date('2012-01-31') + duration({days: ((e.key * 41 + j * 9) % 60) / 4 * 4})})-[:AWARDED_BY]->(e)")
	mustRun(t, eng, "MATCH (e:Entity) CREATE (:Contract {id: e.key * 100 + 90, contractId: 'C-1'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 91, signingDate: date('2012-02-04')})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 92, signingDate: date('2012-02-04'), contractId: 12})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 93, signingDate: localdatetime('2012-02-04T00:00'), contractId: 'C-2'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 94, signingDate: '2012-02-04', contractId: 'C-3'})-[:AWARDED_BY]->(e)")
	const head = "MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WITH b, collect(c) AS cs " +
		"UNWIND cs AS c1 UNWIND cs AS c2 WITH b, c1, c2 "
	const tail = " RETURN c1.id AS a, c2.id AS z ORDER BY a, z"
	const total = 4 * 17 * 17
	for _, f := range []string{
		q055Filter3352,
		"c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId)",
		"c2.signingDate = c1.signingDate OR c2.contractId = c1.contractId",
		"c2.signingDate <> c1.signingDate + duration({days: 4}) AND (c2.f6 < c1.f6 OR c2.contractId >= c1.contractId)",
		"NOT (c2.signingDate > c1.signingDate OR c2.contractId > c1.contractId)",
		"(c2.signingDate > c1.signingDate OR c2.contractId > c1.contractId) AND NOT c2.f6 = c1.f6",
		"NOT c2.signingDate = c1.signingDate OR c2.contractId < c1.contractId",
	} {
		fast := runRows(t, eng, head+"WHERE "+f+tail)
		ref := runRows(t, eng, head+"WHERE ("+f+") = true"+tail)
		if !slices.Equal(fast, ref) {
			t.Fatalf("%s selects %d rows %v, the reference selects %d rows %v", f, len(fast), fast, len(ref), ref)
		}
		if len(fast) == 0 || len(fast) == total {
			t.Fatalf("%s selects %d of %d rows: the fixture does not discriminate", f, len(fast), total)
		}
	}
}
