package cypher

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The tests of this file count what the build of a cached plan does again at each execution
// (rmp #3381).

// TestBindSheet_OneProofForALayout: the programs of one layout are proved by one comparison
// with the maps of the build, and a fact that changed is seen by every one of them.
func TestBindSheet_OneProofForALayout(t *testing.T) {
	r := testfw.Begin(t).Rand()
	memo := &layoutMemo{counting: true}
	rs := newRowSchema(map[string]int{"a": 0, "b": 1, "c": 2})
	sites := make([]int, 2+r.IntN(6))
	build := func(b *buildOpts) []*bindProgram {
		b.layoutMemo = memo
		plans := make([]*rowBindPlan, len(sites))
		for i := range sites {
			plans[i] = newKeyedRowBindPlan(&sites[i], rs, b, nil, nil)
		}
		b.flushBindPlans()
		progs := make([]*bindProgram, len(sites))
		for i, p := range plans {
			progs[i] = p.program()
		}
		return progs
	}
	edge := func(col int) *buildOpts {
		return &buildOpts{
			scalarCols:  map[string]struct{}{"a": {}},
			edgeVarMeta: map[string]edgeVarInfo{"c": {edgeType: "T", edgeCol: col}},
		}
	}
	first := build(edge(2))
	for range 3 {
		before := memo.progProofs.Load()
		if got := build(edge(2)); !slices.Equal(got, first) {
			t.Fatal("an execution with the same facts did not get the stored programs")
		}
		if n := memo.progProofs.Load() - before; n != 1 {
			t.Fatalf("%d comparisons for %d programs of one layout, want 1", n, len(sites))
		}
	}
	for name, b := range map[string]*buildOpts{"no facts": {}, "another column": edge(1)} {
		for i, prog := range build(b) {
			if prog == first[i] {
				t.Fatalf("%s: program %d of other facts was reused", name, i)
			}
			if got, want := prog.vars[0].kind&bindScalarCol != 0, b.scalarCols != nil; got != want {
				t.Fatalf("%s: program %d has a as a scalar: %t, want %t", name, i, got, want)
			}
			if want := b.edgeVarMeta["c"].edgeCol; b.edgeVarMeta != nil && prog.vars[2].meta.edge.edgeCol != want {
				t.Fatalf("%s: program %d reads the edge from column %d, want %d", name, i, prog.vars[2].meta.edge.edgeCol, want)
			}
		}
	}
	// A program resolved by a row, outside a flush, is always compared.
	late := newKeyedRowBindPlan(new(int), rs, edge(2), nil, nil)
	late.bopts.layoutMemo, late.key = memo, new(int)
	if late.program().sheet != nil {
		t.Fatal("a program resolved outside a flush has a sheet")
	}
}

// dossierEngine holds contracts with a buyer each and one of three kinds, over enough columns
// that a body prunes the row it is seeded with.
func dossierEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	e.countMemoHitsForTest = true
	runWrite(t, e, `CREATE CONSTRAINT k3381 FOR (n:Contract) REQUIRE n.id IS UNIQUE`)
	runWrite(t, e, `UNWIND range(0, 11) AS i CREATE (c:Contract {id: 'c' + toString(i), v: i})-[:IN]->(:Proc {name: 'p' + toString(i)}), (c)-[:BY]->(:Entity {name: 'b' + toString(i)})`)
	runWrite(t, e, `CREATE (:Kind {name: 'k0'}), (:Kind {name: 'k1'}), (:Kind {name: 'k2'})`)
	runWrite(t, e, `MATCH (c:Contract), (k:Kind) WHERE k.name = 'k' + toString(c.v % 3) CREATE (c)-[:OF {w: c.v}]->(k)`)
	return e
}

const dossierQuery = `MATCH (c:Contract {id: $id})-[:IN]->(p:Proc) OPTIONAL MATCH (p)-[:NONE]->(x:None)
RETURN c.id AS id, x.name AS none,
  [(c)-[:BY]->(b:Entity) | b.name] AS a1, [(c)-[r:OF]->(k:Kind) | [k.name, r.w]] AS a2,
  [(c)-[:BY]->(b:Entity) | b.name + '!'] AS a3, [(c)-[r:OF]->(k:Kind) | r.w + 1] AS a4,
  [(c)-[:IN]->(q) | q.name] AS a5, [(c)-[:MISS]->(m) | m.name] AS a6, c.v + 1 AS next`

func dossierWant(i int) string {
	return fmt.Sprintf(`"c%d"|null|["b%d"]|[["k%d", %d]]|["b%d!"]|[%d]|["p%d"]|[]|%d|`, i, i, i%3, i, i, i+1, i, i+1)
}

func dossierRow(t *testing.T, e *Engine, i int) string {
	t.Helper()
	res, err := e.Run(context.Background(), dossierQuery, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	var b strings.Builder
	for res.Next() {
		for c := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(c))
		}
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestPlanFacts_WalkedOnce: what a part of the plan mentions is worked out by the first
// execution alone, and the executions after it, each with a parameter of its own, answer as
// they should, also after a write and after a schema change.
func TestPlanFacts_WalkedOnce(t *testing.T) {
	r := testfw.Begin(t).Rand()
	e := dossierEngine(t)
	if got, want := dossierRow(t, e, 3), dossierWant(3); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	entry, _, err := e.parseAndAnalyse(dossierQuery)
	if err != nil {
		t.Fatal(err)
	}
	derived := entry.layouts.factMisses.Load()
	if derived < 2 {
		t.Fatalf("%d facts of the plan: the query does not exercise the memo", derived)
	}
	for range 5 {
		i := r.IntN(12)
		if got, want := dossierRow(t, e, i), dossierWant(i); got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	}
	if n := entry.layouts.factMisses.Load(); n != derived {
		t.Errorf("later executions walked the plan %d times", n-derived)
	}
	runWrite(t, e, `MATCH (:Contract {id: 'c4'})-[:BY]->(b) SET b.name = 'new'`)
	if got, want := dossierRow(t, e, 4), strings.ReplaceAll(dossierWant(4), "b4", "new"); got != want {
		t.Fatalf("after the write:\ngot  %s\nwant %s", got, want)
	}
	runWrite(t, e, `DROP CONSTRAINT k3381`)
	if again, _, err := e.parseAndAnalyse(dossierQuery); err != nil || again == entry {
		t.Fatalf("the schema change kept the plan and what it holds (%v)", err)
	}
	if got, want := dossierRow(t, e, 5), dossierWant(5); got != want {
		t.Fatalf("after the schema change:\ngot  %s\nwant %s", got, want)
	}
}

// TestPlanBuild_LayoutComparedOnce: an execution of a cached lookup compares the row layout of
// its projection once, not once for the items and once more for their expressions.
func TestPlanBuild_LayoutComparedOnce(t *testing.T) {
	testfw.Begin(t)
	e, _ := pointLookupEngine(t)
	run := func(i int) {
		reuseRows(t, e, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))})
	}
	run(1)
	entry, _, err := e.parseAndAnalyse(pointLookupQuery)
	if err != nil {
		t.Fatal(err)
	}
	hits, proofs := entry.layouts.hits.Load(), entry.layouts.progProofs.Load()
	run(2)
	if n := entry.layouts.hits.Load() - hits; n != 1 {
		t.Errorf("one execution compared a stored layout %d times, want 1", n)
	}
	if n := entry.layouts.progProofs.Load() - proofs; n != 1 {
		t.Errorf("one execution compared %d stored programs in full, want 1", n)
	}
}

// TestParallelGate_WaitingSeek: with an index seek waiting for the Selection, the gate of the
// parallel scan does not count the nodes of the label to reach the same answer. Not parallel:
// the counter is of the process.
func TestParallelGate_WaitingSeek(t *testing.T) {
	testfw.Begin(t)
	e, _ := pointLookupEngine(t)
	before := parallelScanCheapDeclineCount.Load()
	if got := reuseRows(t, e, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue("c7")}); got == "" {
		t.Fatal("no row")
	}
	if n := parallelScanCheapDeclineCount.Load() - before; n != 0 {
		t.Errorf("the gate counted the label %d times", n)
	}
	// The same statement on a property no index covers is counted, as before.
	if got := reuseRows(t, e, `MATCH (c:Contract {object: $o}) RETURN c.price AS p, c.year + 1 AS y`, map[string]expr.Value{"o": expr.StringValue("o7")}); got == "" {
		t.Fatal("no row without the index")
	}
	if n := parallelScanCheapDeclineCount.Load() - before; n != 1 {
		t.Errorf("without a seek the gate counted the label %d times, want 1", n)
	}
}
