package cypher

// filter_row_bound_3343_bench_test.go — rmp #3343 and #3346: the per-row cost
// of a filter whose Date bound comes from the outer row, and of single-key
// property reads, on synthetic graphs of wide property bags.
//
//   - BenchmarkQ076Shape3343 is portal-base Q076's third MATCH: every contract of
//     a buyer filtered on a 12-month window starting at the buyer's first
//     signing date, an outer binding.
//   - BenchmarkQ055Shape3343 is Q055's burst filter: pairs of a buyer's
//     contracts compared on their signing dates, bounded by the earlier one
//     plus 30 days.
//   - BenchmarkQ027Shape3346 is Q027: a price band and a third integer key
//     (the year in Q027) over every contract, through the columnar filter.
//   - BenchmarkLazySingleKey3346 is a filter reading one property of a lazy
//     node once, outside the typed grammar.
//
// Layer: short (benchmarks run only under -bench).

import "testing"

// q076Shape3343 is Q076's third MATCH and its filter, counted.
const q076Shape3343 = `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)
WITH b, min(c.signingDate) AS firstSeen
MATCH (b)<-[:AWARDED_BY]-(other:Contract)
WHERE other.signingDate >= firstSeen AND other.signingDate < firstSeen + duration({months: 12})
RETURN count(*)`

// q055Shape3343 is Q055's burst filter, counted.
const q055Shape3343 = `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)
WITH b, collect(c) AS cs
UNWIND cs AS c1
UNWIND cs AS c2
WITH b, c1, c2
WHERE (c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.f00 > c1.f00))
  AND c2.signingDate <= c1.signingDate + duration({days: 30})
RETURN count(*)`

// q027Shape3346 is Q027 with its parameters inlined; f00 stands for the year.
const q027Shape3346 = `MATCH (c:Contract)
WHERE c.price >= 10 AND c.price < 40 AND c.f00 >= 2000
RETURN count(c) AS contracts, sum(c.price) AS awarded`

// qLazySingleKey3346 reads c.price once, in an arithmetic the typed grammar
// does not take, so the boxed predicate reads it through a lazy node.
const qLazySingleKey3346 = `MATCH (c:Contract)
WHERE c.price * 2 >= 60
RETURN count(c)`

func BenchmarkQ076Shape3343(b *testing.B) {
	e := NewEngine(wideBagGraph(b, 100, 200, 22))
	benchCount(b, e, q076Shape3343)
}

func BenchmarkQ055Shape3343(b *testing.B) {
	e := NewEngine(wideBagGraph(b, 100, 30, 22))
	benchCount(b, e, q055Shape3343)
}

func BenchmarkQ027Shape3346(b *testing.B) {
	e := NewEngine(wideBagGraph(b, 100, 200, 22))
	benchCount(b, e, q027Shape3346)
}

func BenchmarkLazySingleKey3346(b *testing.B) {
	for _, c := range []struct {
		name    string
		fillers int
	}{{"Wide24", 22}, {"Narrow4", 2}} {
		b.Run(c.name, func(b *testing.B) {
			e := NewEngine(wideBagGraph(b, 100, 200, c.fillers))
			benchCount(b, e, qLazySingleKey3346)
		})
	}
}
