package cypher

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// newSubqueryProjectionBenchEngine builds the rmp #2616 fixture: persons
// :Person nodes, each with an integer age, joined into one KNOWS chain
// p0 -> p1 -> ... -> p(persons-1).
func newSubqueryProjectionBenchEngine(tb testing.TB, persons int) *Engine {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < persons; i++ {
		id := fmt.Sprintf("p%d", i)
		if err := g.AddNode(id); err != nil {
			tb.Fatal(err)
		}
		if err := g.SetNodeLabel(id, "Person"); err != nil {
			tb.Fatal(err)
		}
		if err := g.SetNodeProperty(id, "age", lpg.Int64Value(int64(i))); err != nil {
			tb.Fatal(err)
		}
		if i > 0 {
			if err := g.AddEdge(fmt.Sprintf("p%d", i-1), id, 1); err != nil {
				tb.Fatal(err)
			}
			if err := g.SetEdgeLabel(fmt.Sprintf("p%d", i-1), id, "KNOWS"); err != nil {
				tb.Fatal(err)
			}
		}
	}
	return NewEngine(g)
}

// subqueryProjectionQuery and optionalMatchQuery are the two spellings of the
// same per-person out-degree that rmp #2616 compares. The subquery sits in
// PROJECTION position, where it is evaluated as an expression per outer row.
const (
	subqueryProjectionQuery = "MATCH (n:Person) RETURN COUNT { MATCH (n)-[:KNOWS]->(m:Person) WHERE m.age >= 0 } AS c"
	optionalMatchQuery      = "MATCH (n:Person) OPTIONAL MATCH (n)-[:KNOWS]->(m:Person) WHERE m.age >= 0 RETURN count(m) AS c"
)

// benchSubqueryProjection runs q to completion b.N times over a cached plan and
// checks the answer: the sum of every row's c is persons-1 for the subquery
// (one row per person), and persons-1 for the aggregate (one row).
func benchSubqueryProjection(b *testing.B, persons int, q string) {
	e := newSubqueryProjectionBenchEngine(b, persons)
	ctx := context.Background()
	want := int64(persons - 1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := e.Run(ctx, q, nil)
		if err != nil {
			b.Fatal(err)
		}
		var sum int64
		for r.Next() {
			v, ok := r.ValueAt(0).(expr.IntegerValue)
			if !ok {
				b.Fatalf("c = %v, want an integer", r.ValueAt(0))
			}
			sum += int64(v)
		}
		if err := r.Err(); err != nil {
			b.Fatal(err)
		}
		if sum != want {
			b.Fatalf("sum(c) = %d, want %d", sum, want)
		}
	}
}

// BenchmarkSubqueryProjection is the rmp #2616 benchmark: a COUNT subquery in
// projection position at 1 and 200 outer rows, beside the OPTIONAL MATCH
// spelling of the same answer as the reference arm. The persons arm is the
// number of :Person nodes; the outer rows are persons (201 for the 200-row arm,
// matching the original measurement, whose chain has 200 KNOWS edges).
func BenchmarkSubqueryProjection(b *testing.B) {
	for _, persons := range []int{1, 201} {
		rows := persons - 1
		if rows == 0 {
			rows = 1
		}
		b.Run(fmt.Sprintf("count_subquery/rows=%d", rows), func(b *testing.B) {
			benchSubqueryProjection(b, persons, subqueryProjectionQuery)
		})
		b.Run(fmt.Sprintf("optional_match/rows=%d", rows), func(b *testing.B) {
			benchSubqueryProjection(b, persons, optionalMatchQuery)
		})
	}
}
