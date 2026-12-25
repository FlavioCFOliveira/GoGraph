package lpg_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// BenchmarkLoad_4019 loads nodes of five properties and four relationships for each into an
// in-memory graph, 1,000 elements in a transaction (rmp #4019). The second one is larger than a page
// cache of 64 MiB, and its relationships are in no order.
func BenchmarkLoad_4019(b *testing.B) {
	const rels, batch = 4, 1000
	for _, nodes := range []int{2_000, 200_000} {
		b.Run(fmt.Sprint(nodes), func(b *testing.B) {
			b.ReportAllocs()
			key := make([]string, nodes)
			for i := range key {
				key[i] = fmt.Sprintf("p%d", i)
			}
			var written, read uint64
			for b.Loop() {
				r := rand.New(rand.NewPCG(4019, 1)) //nolint:gosec // G404: the same graph in every run
				g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
				if err != nil {
					b.Fatal(err)
				}
				load := func(n int, one func(w lpg.WriteView[string, float64], i int) error) {
					for lo := 0; lo < n; lo += batch {
						if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
							w := g.Writer(tx)
							for i := lo; i < min(lo+batch, n); i++ {
								if err := one(w, i); err != nil {
									return err
								}
							}
							return nil
						}); err != nil {
							b.Fatal(err)
						}
					}
				}
				load(nodes, func(w lpg.WriteView[string, float64], i int) error {
					if err := w.AddNode(key[i]); err != nil {
						return err
					}
					if err := w.SetNodeLabel(key[i], "Person"); err != nil {
						return err
					}
					for _, p := range []struct {
						k string
						v lpg.PropertyValue
					}{{"uid", lpg.Int64Value(int64(i))}, {"name", lpg.StringValue("Person " + key[i])}, {"city", lpg.StringValue("city7")},
						{"age", lpg.Int64Value(int64(i % 90))}, {"score", lpg.Int64Value(int64(i * 7919))}} {
						if err := w.SetNodeProperty(key[i], p.k, p.v); err != nil {
							return err
						}
					}
					return nil
				})
				load(rels*nodes, func(w lpg.WriteView[string, float64], i int) error {
					return w.AddEdgeLabeledWithProperty(key[r.IntN(nodes)], key[r.IntN(nodes)], 1, "KNOWS", "since", lpg.Int64Value(int64(i)))
				})
				st := g.Backend().(*paged.Graph[string, float64]).Components().Pager.Stats()
				written, read = written+st.PagesWritten, read+st.PagesRead
				if err := g.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*nodes*(1+rels)), "ns/element")
			b.ReportMetric(float64(written)/float64(b.N), "pages-written/op")
			b.ReportMetric(float64(read)/float64(b.N), "pages-read/op")
		})
	}
}
