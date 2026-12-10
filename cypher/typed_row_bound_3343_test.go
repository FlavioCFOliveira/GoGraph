package cypher

// typed_row_bound_3343_test.go — the typed row Filter path for a node's Date
// property compared with a row-bound operand (rmp #3343), and the single-key
// position memo of the typed filter leaves (rmp #3346).
//
//   - Every DECIDED verdict of the typed path is the exact value the boxed
//     evaluator returns for the same row (TRUE, FALSE and NULL apart), over
//     stored Dates, missing values, values of other kinds, and operand cells
//     that are Dates, NULL or of other kinds; a row whose operand raises is
//     never decided.
//   - Under a correlated shape the shifted bound is computed once per outer
//     row, the rows are decided without the boxed evaluator (no RowContext, so
//     no per-row name lookup) and without allocating, and a wide bag's key is
//     binary-searched only on the first row.
//   - Through the engine, Q076's conjunction selects exactly what the same
//     filter selects when written so that no typed path applies.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// wherePredicate parses `MATCH (n) WHERE <pred> RETURN 1` and returns pred.
func wherePredicate(t *testing.T, pred string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("MATCH (n) WHERE " + pred + " RETURN 1")
	if err != nil {
		t.Fatalf("parse %q: %v", pred, err)
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || len(sq.ReadingClauses) == 0 {
		t.Fatalf("parse %q: %T", pred, q)
	}
	m, ok := sq.ReadingClauses[0].(*ast.Match)
	if !ok || m.Where == nil {
		t.Fatalf("parse %q: no WHERE", pred)
	}
	return m.Where.Predicate
}

// rowDateGraph seeds nodes whose d covers every case the row-date leaf
// distinguishes: wide and narrow bags holding a Date, no d, and d of three
// other kinds. It returns the ids in creation order.
func rowDateGraph(t *testing.T) (*lpg.Graph[string, float64], []graph.NodeID) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const fill = ", f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: 6, f7: 'dddd', f8: 8, f9: 'e'"
	for i, props := range []string{
		"d: date('2012-03-15')" + fill,
		"d: date('2013-01-31')" + fill,
		"d: date('2012-02-29')",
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

// rowDateHarness builds the row plan of a filter over (n, firstSeen), with
// firstSeen a scalar column, and its typed evaluator.
func rowDateHarness(t *testing.T, view *lpg.ReadView[string, float64], pred ast.Expression, reg expr.FunctionRegistry) (*rowBindPlan, *rowTypedPredicate) {
	t.Helper()
	bopts := &buildOpts{scalarCols: map[string]struct{}{"firstSeen": {}}}
	rs := newRowSchema(copySchema(map[string]int{"n": 0, "firstSeen": 1}))
	scalarUse, bail := analyseNodeScalarUseFor(bopts, pred)
	if bail {
		t.Fatal("scalar-use analysis bailed")
	}
	bp := newRowBindPlan(rs, bopts, view, scalarUse)
	rp, ok := newRowTypedPredicate(pred, bp, nil, reg)
	if !ok {
		t.Fatal("typed grammar rejected the predicate")
	}
	return bp, rp
}

func TestRowTypedPredicate_RowDateOperand_MatchesBoxed(t *testing.T) {
	g, ids := rowDateGraph(t)
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	dateCells := []expr.Value{
		expr.DateValue{Year: 2012, Month: 2, Day: 1},
		expr.DateValue{Year: 2012, Month: 3, Day: 15},
		expr.DateValue{Year: 2011, Month: 12, Day: 31},
	}
	otherCells := []expr.Value{nil, expr.Null, expr.StringValue("2012-01-01"), expr.IntegerValue(15400)}
	cells := slices.Concat(dateCells, otherCells)
	rows := make([]exec.Row, 0, len(ids)*len(cells))
	for _, id := range ids {
		for _, c := range cells {
			rows = append(rows, exec.Row{expr.IntegerValue(id), c})
		}
	}
	// Decided at least: the three Date nodes and the node without d, against
	// every Date cell.
	const minDecided = 4 * 3

	preds := make([]string, 0, 4*5+2)
	for _, op := range []string{"<", "<=", ">", ">="} {
		for _, bound := range []string{"firstSeen", "firstSeen + duration({months: 12})", "firstSeen - duration({months: 1, days: 3})", "firstSeen + duration('P10D')"} {
			preds = append(preds, "n.d "+op+" "+bound)
		}
		preds = append(preds, "firstSeen "+op+" n.d")
	}
	// Equality against the row-bound Date is in the grammar since rmp #3352.
	for _, op := range []string{"=", "<>"} {
		preds = append(preds, "n.d "+op+" firstSeen", "n.d "+op+" firstSeen + duration({months: 12})", "firstSeen "+op+" n.d")
	}
	preds = append(preds,
		"n.d >= firstSeen AND n.d < firstSeen + duration({months: 12})",
		"n.d >= firstSeen AND n.i < 3",
	)
	for _, src := range preds {
		t.Run(src, func(t *testing.T) {
			pred := wherePredicate(t, src)
			bp, rp := rowDateHarness(t, view, pred, reg)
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
				if _, isDate := row[1].(expr.DateValue); !isDate {
					t.Fatalf("row %d: decided over a non-Date operand cell %v", i, row[1])
				}
			}
			if decided < minDecided {
				t.Fatalf("typed path decided %d rows, want at least %d", decided, minDecided)
			}
		})
	}

	// An operand that raises is never decided: the boxed path raises it.
	t.Run("raising operand", func(t *testing.T) {
		pred := wherePredicate(t, "n.d < firstSeen + duration(true)")
		bp, rp := rowDateHarness(t, view, pred, reg)
		for i, row := range rows {
			if got, isDecided := rp.eval(row); isDecided {
				t.Fatalf("row %d: decided %v over a raising operand", i, got)
			}
		}
		if _, err := evalRowPooled(pred, rows[0], bp, nil, reg); err == nil {
			t.Fatal("the boxed path did not raise: the case does not test a raising operand")
		}
	})
}

// TestRowTypedPredicate_RowDateOperandNotTyped pins the grammar's gates: an
// operand that is not a scalar column, a call that is not a constant
// duration(), and a registry that may rebind the built-ins keep the boxed path.
func TestRowTypedPredicate_RowDateOperandNotTyped(t *testing.T) {
	g, _ := rowDateGraph(t)
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	userReg := newNowAwareRegistry(funcs.NewRegistry(), time.Unix(0, 0))
	for _, tc := range []struct {
		pred string
		reg  expr.FunctionRegistry
	}{
		{"n.d < m", reg}, // m is a node column
		{"n.d < firstSeen + duration({months: n.i})", reg},    // argument read from the row
		{"n.d < firstSeen + date('2012-01-01')", reg},         // not duration()
		{"n.d < firstSeen + duration({months: 12})", userReg}, // user registry
	} {
		t.Run(tc.pred, func(t *testing.T) {
			bopts := &buildOpts{scalarCols: map[string]struct{}{"firstSeen": {}}}
			rs := newRowSchema(copySchema(map[string]int{"n": 0, "firstSeen": 1, "m": 2}))
			bp := newRowBindPlan(rs, bopts, view, nil)
			if _, ok := newRowTypedPredicate(wherePredicate(t, tc.pred), bp, nil, tc.reg); ok {
				t.Fatalf("typed grammar accepted %q", tc.pred)
			}
		})
	}
}

// TestRowTypedPredicate_RowDateBoundOncePerOuterRow is the counter test of
// rmp #3343 and #3346 on Q076's third filter: outer rows × inner rows, the
// outer cell repeated across its inner rows as a correlated apply emits it.
func TestRowTypedPredicate_RowDateBoundOncePerOuterRow(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const inner = 30
	mustRun(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS j CREATE (:C {j: j, signingDate: date('2012-01-01') + duration({days: j * 13}), "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})", inner))
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	pred := wherePredicate(t, "n.signingDate >= firstSeen AND n.signingDate < firstSeen + duration({months: 12})")
	bopts := &buildOpts{scalarCols: map[string]struct{}{"firstSeen": {}}}
	rs := newRowSchema(copySchema(map[string]int{"n": 0, "firstSeen": 1}))
	scalarUse, _ := analyseNodeScalarUseFor(bopts, pred)
	bp := newRowBindPlan(rs, bopts, view, scalarUse)
	rp, ok := newRowTypedPredicate(pred, bp, nil, reg)
	if !ok {
		t.Fatal("typed grammar rejected Q076's filter")
	}

	const outer = 12
	kept := 0
	for o := range outer {
		firstSeen := expr.DateValue{Year: 2012, Month: 1 + o%12, Day: 1 + o}
		for _, id := range ids {
			row := exec.Row{expr.IntegerValue(id), firstSeen}
			got, decided := rp.eval(row)
			if !decided {
				t.Fatalf("outer %d node %d: undecided; the boxed evaluator would run", o, id)
			}
			if expr.IsTruthy(got) {
				kept++
			}
		}
	}
	if kept == 0 || kept == outer*inner {
		t.Fatalf("kept %d of %d rows: the fixture does not discriminate", kept, outer*inner)
	}
	if n := rp.boundEvals.Load(); n != outer {
		t.Fatalf("bound evaluated %d times over %d outer rows, want once per outer row", n, outer)
	}
	// One binary search, on the first row; every later row of the same key
	// set finds signingDate at its memoised position. Both leaves read n's
	// signingDate through one receiver group (rmp #3351).
	for i := range rp.own.reads.groups {
		if s := rp.own.reads.groups[i].hint.Searches; s != 1 {
			t.Fatalf("group %d: %d searches, want 1", i, s)
		}
	}
	// No RowContext, no lazy node, no boxed operand: a decided row allocates
	// nothing.
	row := exec.Row{expr.IntegerValue(ids[3]), expr.DateValue{Year: 2012, Month: 2, Day: 1}}
	rp.eval(row)
	if n := testing.AllocsPerRun(100, func() { rp.eval(row) }); n != 0 {
		t.Fatalf("a decided row allocates %v", n)
	}
}

// TestRowTypedPredicate_ConcurrentEval checks under -race that the evaluator's
// per-row state is lent to one goroutine at a time: concurrent callers get the
// sequential verdicts.
func TestRowTypedPredicate_ConcurrentEval(t *testing.T) {
	g, ids := rowDateGraph(t)
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	pred := wherePredicate(t, "n.d >= firstSeen AND n.d < firstSeen + duration({months: 12})")
	_, rp := rowDateHarness(t, view, pred, reg)
	cells := []expr.Value{expr.DateValue{Year: 2012, Month: 2, Day: 1}, expr.DateValue{Year: 2012, Month: 3, Day: 15}}
	type verdict struct {
		v       expr.Value
		decided bool
	}
	rows := make([]exec.Row, 0, len(ids)*len(cells))
	want := make([]verdict, 0, len(ids)*len(cells))
	for _, id := range ids {
		for _, c := range cells {
			row := exec.Row{expr.IntegerValue(id), c}
			v, d := rp.eval(row)
			rows, want = append(rows, row), append(want, verdict{v, d})
		}
	}
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for w := range 4 {
		wg.Go(func() {
			for r := range 200 {
				i := (r*7 + w) % len(rows)
				v, d := rp.eval(rows[i])
				if d != want[i].decided || (d && (expr.IsNull(v) != expr.IsNull(want[i].v) || (!expr.IsNull(v) && v != want[i].v))) {
					select {
					case errs <- fmt.Sprintf("row %d: (%v, %v), want (%v, %v)", i, v, d, want[i].v, want[i].decided):
					default:
					}
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

// TestFilterRowDateConjunction_MatchesReference is Q076's third MATCH through
// the engine: the conjunction selects exactly what the reference, written so
// that no typed or unboxed path applies, selects — over Dates, missing values
// and stored values of other kinds.
func TestFilterRowDateConjunction_MatchesReference(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	mustRun(t, eng, "UNWIND range(0, 5) AS i CREATE (:Entity {key: i})")
	mustRun(t, eng, "MATCH (e:Entity) UNWIND range(0, 23) AS j "+
		"CREATE (:Contract {id: e.key * 100 + j, kind: 'date', f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, "+
		"signingDate: date('2012-01-31') + duration({days: (e.key * 41 + j * 47) % 1100})})-[:AWARDED_TO]->(e), "+
		"(:Contract {id: e.key * 100 + 50 + j, signingDate: date('2012-01-31') + duration({days: (e.key * 23 + j * 31) % 1100})})-[:AWARDED_BY]->(e)")
	mustRun(t, eng, "MATCH (e:Entity) CREATE (:Contract {id: e.key * 100 + 90})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 91, signingDate: '2012-06-01'})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 92, signingDate: localdatetime('2012-06-01T00:00')})-[:AWARDED_BY]->(e), "+
		"(:Contract {id: e.key * 100 + 93, signingDate: 15500})-[:AWARDED_BY]->(e)")
	const head = "MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract) WHERE c.kind = 'date' " +
		"WITH s, min(c.signingDate) AS firstSeen " +
		"MATCH (s)<-[:AWARDED_TO]-(c:Contract) WHERE c.signingDate < firstSeen + duration({months: 12}) " +
		"WITH s, firstSeen, count(c) AS captured " +
		"MATCH (s)<-[:AWARDED_BY]-(other:Contract) "
	fast := runRows(t, eng, head+"WHERE other.signingDate >= firstSeen AND other.signingDate < firstSeen + duration({months: 12}) "+
		"RETURN other.id AS id ORDER BY id")
	ref := runRows(t, eng, head+"WITH other, firstSeen, other.signingDate AS d, duration({months: 12}) AS y "+
		"WITH other, d, firstSeen, firstSeen + y AS fwd WHERE d >= firstSeen AND d < fwd RETURN other.id AS id ORDER BY id")
	if !slices.Equal(fast, ref) {
		t.Fatalf("the conjunction selects %v, the reference selects %v", fast, ref)
	}
	if len(fast) == 0 || len(fast) == 6*24 {
		t.Fatalf("the conjunction selects %d rows: the fixture does not discriminate", len(fast))
	}
}
