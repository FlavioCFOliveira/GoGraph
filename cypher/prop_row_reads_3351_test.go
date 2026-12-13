package cypher

// prop_row_reads_3351_test.go — one bag resolution per receiver node per row
// (rmp #3351): the typed row and chunk evaluators read each receiver node's
// keys in one call per row, and their verdicts are exactly those of reading
// every leaf directly, as the evaluators did before.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// q076Filter3351 is portal-base Q076's third filter over (n, firstSeen): both
// conjuncts read n.signingDate.
const q076Filter3351 = "n.signingDate >= firstSeen AND n.signingDate < firstSeen + duration({months: 12})"

// TestRowTypedPredicate_Q076OneBagResolutionPerRow is the counter test of rmp
// #3351 on the Q076 shape: each row resolves n's bag once, although both
// conjuncts read n.signingDate. Before #3351 each conjunct resolved it.
func TestRowTypedPredicate_Q076OneBagResolutionPerRow(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngineWithOptions(g, EngineOptions{})
	const inner = 30
	mustRun(t, eng, fmt.Sprintf("UNWIND range(1, %d) AS j CREATE (:C {signingDate: date('2012-01-01') + duration({days: j * 13}), "+
		"f0: 0, f1: 'a', f2: 2, f3: 'bb', f4: 4, f5: 'ccc', f6: j, f7: 'dddd', f8: 8, f9: 'e'})", inner))
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	view := g.ReadAt(nil)
	reg := newNowAwareRegistry(newGraphAwareRegistry(funcs.DefaultRegistry, view), time.Unix(0, 0))
	_, rp := rowDateHarness(t, view, wherePredicate(t, q076Filter3351), reg)
	if n := len(rp.own.reads.groups); n != 1 {
		t.Fatalf("%d receiver groups, want 1", n)
	}

	const outer = 6
	rows, kept := 0, 0
	for o := range outer {
		firstSeen := expr.DateValue{Year: 2012, Month: 1 + o, Day: 1 + o}
		for _, id := range ids {
			got, decided := rp.eval(exec.Row{expr.IntegerValue(id), firstSeen})
			if !decided {
				t.Fatalf("outer %d node %d: undecided", o, id)
			}
			rows++
			if expr.IsTruthy(got) {
				kept++
			}
		}
	}
	if kept == 0 || kept == rows {
		t.Fatalf("kept %d of %d rows: the fixture does not discriminate", kept, rows)
	}
	if n := rp.own.reads.resolves(); n != rows {
		t.Fatalf("%d bag resolutions over %d rows, want one per row", n, rows)
	}
}

// TestTypedChunk_Q027OneBagResolutionPerRow is the counter test of rmp #3351
// on the Q027 shape through the chunk evaluator: three leaves read two keys of
// one node, resolved once per row, with every verdict that of reading each
// leaf directly.
func TestTypedChunk_Q027OneBagResolutionPerRow(t *testing.T) {
	g, _, ids := wideContracts(t, 40)
	view := g.ReadAt(nil)
	pred := wherePredicate(t, "n.price >= 100.0 AND n.price < 1500.0 AND n.year = 2011")
	tp, ok := parseTypedPredicate(pred, map[string]int{"n": 0}, nil, funcs.DefaultRegistry, &buildOpts{}, false, false)
	if !ok {
		t.Fatal("typed grammar rejected Q027's filter")
	}
	var specs []readGroupSpec
	tp.bindReads(&specs)
	if len(specs) != 1 || !slices.Equal(specs[0].keys, []string{"price", "year"}) {
		t.Fatalf("receiver groups %+v, want one of [price year]", specs)
	}
	r := newPropRowReads(specs)
	src := exec.NewChunk(len(ids), expr.KindInteger)
	for _, id := range ids {
		src.PutInt64(0, int64(id))
	}
	kept := 0
	for row := range src.Len() {
		r.nextRow()
		k, d := tp.evalChunk(src, row, view, nil, r)
		wk, wd := tp.evalChunk(src, row, view, nil, nil)
		if k != wk || d != wd {
			t.Fatalf("row %d: grouped (%v, %v), direct (%v, %v)", row, k, d, wk, wd)
		}
		if k && d {
			kept++
		}
	}
	if kept == 0 || kept == src.Len() {
		t.Fatalf("kept %d of %d rows: the fixture does not discriminate", kept, src.Len())
	}
	if n := r.resolves(); n != src.Len() {
		t.Fatalf("%d bag resolutions over %d rows, want one per row", n, src.Len())
	}
}

// parsePred3351 parses `MATCH (n), (m) WHERE <pred> RETURN 1` and returns pred.
func parsePred3351(rt *rapid.T, pred string) ast.Expression {
	q, err := parser.Parse("MATCH (n), (m) WHERE " + pred + " RETURN 1")
	if err != nil {
		rt.Fatalf("parse %q: %v", pred, err)
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || len(sq.ReadingClauses) == 0 {
		rt.Fatalf("parse %q: %T", pred, q)
	}
	m, ok := sq.ReadingClauses[0].(*ast.Match)
	if !ok || m.Where == nil {
		rt.Fatalf("parse %q: no WHERE", pred)
	}
	return m.Where.Predicate
}

// genPred3351 draws a conjunction of one to four typed leaves over n and m:
// comparisons, IN lists and label tests, on keys that repeat across leaves,
// one never interned.
func genPred3351(rt *rapid.T) string {
	keys := []string{"k0", "k1", "k2", "never"}
	ops := []string{"<", "<=", ">", ">=", "=", "<>"}
	n := rapid.IntRange(1, 4).Draw(rt, "leaves")
	leaves := make([]string, n)
	for i := range n {
		name := fmt.Sprintf("leaf%d", i)
		v := rapid.SampledFrom([]string{"n", "m"}).Draw(rt, name+"/var")
		k := rapid.SampledFrom(keys).Draw(rt, name+"/key")
		c := rapid.IntRange(-2, 4).Draw(rt, name+"/c")
		switch rapid.IntRange(0, 3).Draw(rt, name+"/kind") {
		case 0:
			leaves[i] = fmt.Sprintf("%s.%s IN [%d, %d]", v, k, c, c+2)
		case 1:
			leaves[i] = v + ":L"
		default:
			leaves[i] = fmt.Sprintf("%s.%s %s %d", v, k, rapid.SampledFrom(ops).Draw(rt, name+"/op"), c)
		}
	}
	return strings.Join(leaves, " AND ")
}

// genValue3351 draws a stored value: mostly an integer the leaves compare,
// sometimes a kind they leave undecided.
func genValue3351(rt *rapid.T, label string) lpg.PropertyValue {
	switch rapid.IntRange(0, 5).Draw(rt, label+"/kind") {
	case 0:
		return lpg.StringValue("x")
	case 1:
		return lpg.Float64Value(1.5)
	default:
		return lpg.Int64Value(int64(rapid.IntRange(-2, 4).Draw(rt, label+"/int")))
	}
}

// TestPropRowReads_MatchesDirectReads is the property-based equivalence test of
// rmp #3351: over nodes with narrow, wide and map-tier bags, at the current
// version and at a snapshot that later writes left undo records behind, with
// writes between rows at the current version, the typed chunk and row
// evaluators decide every row exactly as reading every leaf directly does.
func TestPropRowReads_MatchesDirectReads(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := lpg.New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }()
		nNodes := rapid.IntRange(2, 5).Draw(rt, "nodes")
		names := make([]string, nNodes)
		ids := make([]graph.NodeID, nNodes)
		set := func(name, key string, v lpg.PropertyValue) {
			if err := g.SetNodeProperty(name, key, v); err != nil {
				rt.Fatal(err)
			}
		}
		for i := range nNodes {
			name := fmt.Sprintf("n%d", i)
			names[i] = name
			if err := g.AddNode(name); err != nil {
				rt.Fatal(err)
			}
			for k := range 3 {
				if rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("%s/k%d/absent", name, k)) != 0 {
					set(name, fmt.Sprintf("k%d", k), genValue3351(rt, fmt.Sprintf("%s/k%d", name, k)))
				}
			}
			// Narrow, wide and map-tier bags (more than 128 records).
			for f := range rapid.SampledFrom([]int{0, 2, 12, 130}).Draw(rt, name+"/fillers") {
				set(name, fmt.Sprintf("f%03d", f), lpg.Int64Value(int64(f)))
			}
			if rapid.Bool().Draw(rt, name+"/label") {
				if err := g.SetNodeLabel(name, "L"); err != nil {
					rt.Fatal(err)
				}
			}
			ids[i], _ = g.AdjList().Mapper().Lookup(name)
		}
		write := func(label string) {
			name := rapid.SampledFrom(names).Draw(rt, label+"/node")
			key := rapid.SampledFrom([]string{"k0", "k1", "k2"}).Draw(rt, label+"/key")
			if rapid.Bool().Draw(rt, label+"/del") {
				if err := g.DelNodeProperty(name, key); err != nil {
					rt.Fatal(err)
				}
				return
			}
			set(name, key, genValue3351(rt, label+"/val"))
		}

		snap := g.BeginRead()
		defer g.EndRead(snap)
		for w := range rapid.IntRange(0, 4).Draw(rt, "writes") {
			write(fmt.Sprintf("w%d", w))
		}

		predText := genPred3351(rt)
		pred := parsePred3351(rt, predText)
		schema := map[string]int{"n": 0, "m": 1}
		nRows := rapid.IntRange(1, 12).Draw(rt, "rows")
		pairs := make([][2]graph.NodeID, nRows)
		for i := range pairs {
			pairs[i] = [2]graph.NodeID{
				ids[rapid.IntRange(0, nNodes-1).Draw(rt, fmt.Sprintf("r%d/n", i))],
				ids[rapid.IntRange(0, nNodes-1).Draw(rt, fmt.Sprintf("r%d/m", i))],
			}
		}
		for _, s := range []*lpg.Snapshot{nil, snap} {
			view := g.ReadAt(s)
			tp, ok := parseTypedPredicate(pred, schema, nil, funcs.DefaultRegistry, &buildOpts{}, true, false)
			if !ok {
				rt.Fatalf("chunk grammar rejected %q", predText)
			}
			var specs []readGroupSpec
			tp.bindReads(&specs)
			r := newPropRowReads(specs)

			bopts := &buildOpts{}
			scalarUse, _ := analyseNodeScalarUseFor(bopts, pred)
			bp := newRowBindPlan(newRowSchema(copySchema(schema)), bopts, view, scalarUse)
			rp, ok := newRowTypedPredicate(pred, bp, nil, funcs.DefaultRegistry)
			if !ok {
				rt.Fatalf("row grammar rejected %q", predText)
			}

			for i, p := range pairs {
				if s == nil && rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("r%d/write", i)) == 0 {
					write(fmt.Sprintf("r%d", i)) // a write between rows, never within one
				}
				src := exec.NewChunk(1, expr.KindInteger, expr.KindInteger)
				src.PutInt64(0, int64(p[0]))
				src.PutInt64(1, int64(p[1]))
				r.nextRow()
				k, d := tp.evalChunk(src, 0, view, nil, r)
				wk, wd := tp.evalChunk(src, 0, view, nil, nil)
				if k != wk || d != wd {
					rt.Fatalf("%q snap=%v row %d: chunk grouped (%v, %v), direct (%v, %v)", predText, s != nil, i, k, d, wk, wd)
				}
				row := exec.Row{expr.IntegerValue(p[0]), expr.IntegerValue(p[1])}
				v, dec := rp.eval(row)
				want := rp.tp.evalRow(row, bp.resolved(), rp, nil)
				if got := triOf(v, dec); got != want {
					rt.Fatalf("%q snap=%v row %d: row grouped %v, direct %v", predText, s != nil, i, got, want)
				}
			}
		}
	})
}

// triOf maps [rowTypedPredicate.eval]'s result back to its [triState].
func triOf(v expr.Value, decided bool) triState {
	switch {
	case !decided:
		return triUndecided
	case expr.IsNull(v):
		return triNull
	case v == expr.BoolValue(true):
		return triTrue
	}
	return triFalse
}

// TestPropRowReads_ConcurrentWriters runs the typed evaluators under -race
// against writers flipping n.k between -1 and 1. At a snapshot taken before the
// writers, every verdict — through the state or, for a concurrent caller that
// finds it taken, directly — is the pre-write one. At the current version an
// evaluator that holds its state reads n.k once per row, so the contradiction
// `n.k >= 0 AND n.k < 0` is never TRUE.
func TestPropRowReads_ConcurrentWriters(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	const nodes = 6
	names := make([]string, nodes)
	ids := make([]graph.NodeID, nodes)
	for i := range nodes {
		names[i] = fmt.Sprintf("n%d", i)
		if err := g.AddNode(names[i]); err != nil {
			t.Fatal(err)
		}
		for f := range 12 { // a wide bag
			if err := g.SetNodeProperty(names[i], fmt.Sprintf("f%02d", f), lpg.Int64Value(int64(f))); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.SetNodeProperty(names[i], "k", lpg.Int64Value(1)); err != nil {
			t.Fatal(err)
		}
		ids[i], _ = g.AdjList().Mapper().Lookup(names[i])
	}
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	schema := map[string]int{"n": 0}
	snapView := g.ReadAt(snap)
	positive := wherePredicate(t, "n.k >= 0 AND n.k > -5 AND n.f03 = 3")
	tpSnap, ok := parseTypedPredicate(positive, schema, nil, funcs.DefaultRegistry, &buildOpts{}, false, false)
	if !ok {
		t.Fatal("typed grammar rejected the snapshot predicate")
	}
	shared := tpSnap.chunkPredicate(snapView) // lent across the readers
	contradiction := wherePredicate(t, "n.k >= 0 AND n.k < 0")

	const writers, readers, rounds = 2, 4, 300
	var wg sync.WaitGroup
	errs := make(chan string, readers)
	report := func(s string) {
		select {
		case errs <- s:
		default:
		}
	}
	for w := range writers {
		wg.Go(func() {
			for r := range rounds {
				v := int64(1 - 2*((r+w)%2))
				if err := g.SetNodeProperty(names[(r+w)%nodes], "k", lpg.Int64Value(v)); err != nil {
					report(err.Error())
					return
				}
			}
		})
	}
	for rd := range readers {
		wg.Go(func() {
			// Each reader owns a current-version evaluator, so it always holds
			// its state.
			cur := g.ReadAt(nil)
			bopts := &buildOpts{}
			scalarUse, _ := analyseNodeScalarUseFor(bopts, contradiction)
			bp := newRowBindPlan(newRowSchema(copySchema(schema)), bopts, cur, scalarUse)
			rp, ok := newRowTypedPredicate(contradiction, bp, nil, funcs.DefaultRegistry)
			if !ok {
				report("typed grammar rejected the contradiction")
				return
			}
			src := exec.NewChunk(nodes, expr.KindInteger)
			for _, id := range ids {
				src.PutInt64(0, int64(id))
			}
			for r := range rounds {
				row := (r + rd) % nodes
				if keep, decided := shared(src, row); !keep || !decided {
					report(fmt.Sprintf("snapshot row %d: (%v, %v), want (true, true)", row, keep, decided))
					return
				}
				if v, decided := rp.eval(exec.Row{expr.IntegerValue(ids[row])}); decided && v == expr.BoolValue(true) {
					report(fmt.Sprintf("current row %d: n.k >= 0 AND n.k < 0 is TRUE", row))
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
