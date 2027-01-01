package cypher

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// BenchmarkRelCount measures a count of the relationships of one type on graphs
// of growing size (rmp #3582); pages/op is the page accesses of one statement.
func BenchmarkRelCount(b *testing.B) {
	for _, nodes := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("nodes=%d", nodes), func(b *testing.B) {
			eng := NewEngine(lpgtest.StringFloat64(b))
			defer func() { _ = eng.Close() }()
			res, err := eng.RunInTx(b.Context(), fmt.Sprintf(
				"UNWIND range(1, %d) AS i CREATE (a)-[:T]->(b), (b)-[:T]->(a), (a)-[:U]->(a)", nodes/2), nil)
			if err == nil {
				err = res.Close()
			}
			if err != nil {
				b.Fatal(err)
			}
			pager := pagedGraphOf(eng.g).Components().Pager
			before := pager.Stats()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				res, err := eng.Run(b.Context(), "MATCH ()-[r:T]->() RETURN count(r) AS c", nil)
				if err != nil {
					b.Fatal(err)
				}
				if !res.Next() || res.ValueAt(0) != expr.IntegerValue(nodes) {
					b.Fatalf("wrong count: %v", res.Err())
				}
				if err := res.Close(); err != nil {
					b.Fatal(err)
				}
			}
			after := pager.Stats()
			b.ReportMetric(float64(after.Hits+after.Faults-before.Hits-before.Faults)/float64(b.N), "pages/op")
		})
	}
}
