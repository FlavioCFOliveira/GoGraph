package cypher

// wide_bag_read_3342_bench_test.go — rmp #3342: the per-row cost of finding the
// keys a filter reads in a node's property bag, on a synthetic graph.
//
//   - BenchmarkWideBagFilter3342/Wide24 is the shape of portal-base Q076's third
//     MATCH: contracts of 24 properties (a wide bag, behind its sorted offset
//     index) filtered on two of them, read three times per row.
//   - BenchmarkWideBagFilter3342/Narrow4 is the same filter on contracts of 4
//     properties (a narrow bag, scanned), to show the narrow path is not slower.
//
// Layer: short (benchmarks run only under -bench).

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// wideBagGraph builds buyers :Entity nodes, each the buyer of perBuyer
// :Contract nodes carrying a Date signingDate, an integer price and fillers
// more properties of strings of varying length and integers.
func wideBagGraph(tb testing.TB, buyers, perBuyer, fillers int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	var props strings.Builder
	props.WriteString("price: j, signingDate: date('2012-01-01') + duration({days: (b.key * 37 + j * 11) % 900})")
	for i := range fillers {
		if i%3 == 0 {
			fmt.Fprintf(&props, ", f%02d: b.key * 100 + j + %d", i, i)
		} else {
			fmt.Fprintf(&props, ", f%02d: substring('abcdefghijklmnopqrstuvwxyz0123456789', 0, (j * %d + b.key) %% 30)", i, i+1)
		}
	}
	drainOne(tb, e, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:Entity {key: i})", buyers-1))
	drainOne(tb, e, fmt.Sprintf("MATCH (b:Entity) UNWIND range(1, %d) AS j CREATE (:Contract {%s})-[:AWARDED_BY]->(b)",
		perBuyer, props.String()))
	return g
}

// qWideBagFilter reads signingDate twice and price once per contract.
const qWideBagFilter = `MATCH (b:Entity)<-[:AWARDED_BY]-(other:Contract)
WHERE other.signingDate >= date('2012-06-01') AND other.signingDate < date('2013-09-01') AND other.price > 3
RETURN count(*)`

func BenchmarkWideBagFilter3342(b *testing.B) {
	for _, c := range []struct {
		name    string
		fillers int
	}{{"Wide24", 22}, {"Narrow4", 2}} {
		b.Run(c.name, func(b *testing.B) {
			e := NewEngine(wideBagGraph(b, 200, 60, c.fillers))
			benchCount(b, e, qWideBagFilter)
		})
	}
}
