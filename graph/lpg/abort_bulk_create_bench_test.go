package lpg

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// BenchmarkAbortBulkCreate is the abort of one transaction that created n nodes
// — the large-rollback shape of rmp #3122 and #3125 — timed from the abort to
// the return of [Graph.EndVersionedTx], which withdraws every node-life record
// the transaction wrote. "create+remove" also removes each node it created, so
// every node is entered twice in the transaction's node-life write set. Each
// iteration builds its graph and transaction outside the timer.
func BenchmarkAbortBulkCreate(b *testing.B) {
	const n = 100000
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("n%d", i)
	}
	for _, remove := range []bool{false, true} {
		name := "create"
		if remove {
			name = "create+remove"
		}
		b.Run(fmt.Sprintf("%s/n=%d", name, n), func(b *testing.B) {
			b.ReportAllocs()
			b.StopTimer()
			for i := 0; i < b.N; i++ {
				g := New[string, float64](adjlist.Config{})
				tx := g.BeginVersionedTx()
				w := g.Writer(tx)
				for _, k := range keys {
					if err := w.AddNode(k); err != nil {
						b.Fatal(err)
					}
					if remove {
						if _, err := w.RemoveNode(k); err != nil {
							b.Fatal(err)
						}
					}
				}
				doomForTest(tx)
				runtime.GC()
				b.StartTimer()
				g.EndVersionedTx(tx)
				b.StopTimer()
				_ = g.Close()
			}
		})
	}
}
