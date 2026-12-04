package cypher

// vle_prune_bench_test.go — rmp #2164: the endpoint-pruning variable-length
// expand costs the number of reachable nodes, the path enumeration the number of
// paths. On n nodes of out-degree b, a depth-d expansion has b^d paths but at
// most n endpoints; the sub-benchmarks sweep b with n and d fixed, so the
// enumerating arm grows with b^d while the pruned arm saturates at n.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func BenchmarkVLEPruneBranching(b *testing.B) {
	const (
		n     = 500
		depth = 5
	)
	q := fmt.Sprintf("MATCH (a:N {i:0})-[:R*1..%d]->(c) RETURN DISTINCT c.i AS ci", depth)
	for _, branching := range []int{2, 4, 8} {
		g := lpg.New[string, float64](adjlist.Config{})
		for i := range n {
			k := fmt.Sprintf("n%d", i)
			if err := g.AddNode(k); err != nil {
				b.Fatal(err)
			}
			if err := g.SetNodeLabel(k, "N"); err != nil {
				b.Fatal(err)
			}
			if err := g.SetNodeProperty(k, "i", lpg.Int64Value(int64(i))); err != nil {
				b.Fatal(err)
			}
		}
		for i := range n {
			for j := 1; j <= branching; j++ {
				dst := fmt.Sprintf("n%d", (i*7+j*13)%n)
				if err := g.AddEdgeLabeled(fmt.Sprintf("n%d", i), dst, 1, "R"); err != nil {
					b.Fatal(err)
				}
			}
		}
		for _, mode := range []struct {
			name    string
			disable bool
		}{{"prune", false}, {"enumerate", true}} {
			e := NewEngineWithOptions(g, EngineOptions{DisableVarLengthPruning: mode.disable})
			b.Run(fmt.Sprintf("b=%d/mode=%s", branching, mode.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					res, err := e.Run(context.Background(), q, nil)
					if err != nil {
						b.Fatal(err)
					}
					for res.Next() {
					}
					if err := res.Err(); err != nil {
						b.Fatal(err)
					}
					_ = res.Close()
				}
			})
		}
	}
}
