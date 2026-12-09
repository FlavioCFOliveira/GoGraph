package cypher

// filter_row_waste_bench_test.go — rmp #3330 and #3331: the per-row expression
// waste of portal-base Q076 and Q077, reproduced on a synthetic graph.
//
//   - BenchmarkFilterTemporalBound is Q076's second MATCH: a date property
//     compared, per row, with `firstSeen + duration({months: 12})`.
//   - BenchmarkFilterIncomingPatternPredicate is Q077's first MATCH: a typed
//     incoming pattern predicate on an anchor whose in-degree is in the hundreds.
//
// Layer: short (benchmarks run only under -bench).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// rowWasteGraph builds entities entities, each awarded perEntity contracts
// (:Contract)-[:AWARDED_TO]->(:Entity) carrying a Date signingDate, and gives
// every tenth entity perEntity more contracts (:Contract)-[:AWARDED_BY]->(e).
func rowWasteGraph(tb testing.TB, entities, perEntity int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	for _, q := range []string{
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:Entity {key: i})", entities-1),
		fmt.Sprintf("MATCH (e:Entity) UNWIND range(1, %d) AS j "+
			"CREATE (:Contract {price: j, signingDate: date('2012-01-01') + duration({days: (e.key * 37 + j * 11) %% 900})})-[:AWARDED_TO]->(e)", perEntity),
		fmt.Sprintf("MATCH (e:Entity) WHERE e.key %% 10 = 0 UNWIND range(1, %d) AS j "+
			"CREATE (:Contract {price: j})-[:AWARDED_BY]->(e)", perEntity),
	} {
		drainOne(tb, e, q)
	}
	return g
}

// drainOne runs q in its own transaction and drains it.
func drainOne(tb testing.TB, e *Engine, q string) {
	tb.Helper()
	res, err := e.RunInTx(context.Background(), q, nil)
	if err != nil {
		tb.Fatalf("RunInTx(%q): %v", q, err)
	}
	for res.Next() { // intentional full drain
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("Err(%q): %v", q, err)
	}
	if err := res.Close(); err != nil {
		tb.Fatalf("Close(%q): %v", q, err)
	}
}

// countOf runs a single-row, single-column query and returns its value.
func countOf(tb testing.TB, e *Engine, q string) expr.Value {
	tb.Helper()
	r, err := e.Run(context.Background(), q, nil)
	if err != nil {
		tb.Fatalf("Run(%q): %v", q, err)
	}
	var v expr.Value
	for r.Next() {
		v = r.ValueAt(0)
	}
	if err := r.Err(); err != nil {
		tb.Fatalf("Err(%q): %v", q, err)
	}
	if err := r.Close(); err != nil {
		tb.Fatalf("Close(%q): %v", q, err)
	}
	return v
}

// q076Shape is Q076's second MATCH and its filter, counted.
const q076Shape = `MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)
WITH s, min(c.signingDate) AS firstSeen
MATCH (s)<-[:AWARDED_TO]-(c:Contract)
WHERE c.signingDate < firstSeen + duration({months: 12})
RETURN count(*)`

// q077Shape is Q077's first MATCH and its pattern predicate, counted.
const q077Shape = `MATCH (e:Entity)<-[:AWARDED_TO]-(c:Contract)
WHERE (e)<-[:AWARDED_BY]-(:Contract)
RETURN count(*)`

func benchCount(b *testing.B, e *Engine, q string) {
	b.Helper()
	want := countOf(b, e, q)
	b.ReportAllocs()
	for b.Loop() {
		if got := countOf(b, e, q); !got.Equal(want).(expr.BoolValue) {
			b.Fatalf("count = %v, want %v", got, want)
		}
	}
}

func BenchmarkFilterTemporalBound(b *testing.B) {
	e := NewEngine(rowWasteGraph(b, 200, 60))
	benchCount(b, e, q076Shape)
}

func BenchmarkFilterIncomingPatternPredicate(b *testing.B) {
	e := NewEngine(rowWasteGraph(b, 60, 400))
	benchCount(b, e, q077Shape)
}
