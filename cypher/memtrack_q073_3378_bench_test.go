package cypher_test

// memtrack_q073_3378_bench_test.go — rmp #3378: the cost of statement memory
// tracking on the Q073 shape, the aggregation that motivated it. The same
// binary runs the statement with tracking off (MemoryBudget < 0) and on
// (MemoryBudget 0, the default), so the difference is the tracking alone.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func BenchmarkMem3378Q073Tracking(b *testing.B) {
	const q = `MATCH (e:Entity)
WHERE e.nif IS NOT NULL
UNWIND e.names AS variant
WITH toLower(trim(variant)) AS name, collect(DISTINCT e.nif) AS nifs
WHERE size(nifs) >= 2
RETURN name, nifs, size(nifs) AS holders
ORDER BY holders DESC, name
LIMIT $limit`
	for _, bc := range []struct {
		name   string
		budget int64
	}{{"tracking=off", -1}, {"tracking=on", 0}} {
		b.Run(bc.name, func(b *testing.B) {
			eng := cypher.NewEngineWithOptions(lpg.New[string, float64](adjlist.Config{}), cypher.EngineOptions{MemoryBudget: bc.budget})
			defer func() { _ = eng.Close() }()
			ctx := context.Background()
			drain := func(q string, params map[string]any) {
				res, err := eng.RunAny(ctx, q, params)
				if err != nil {
					b.Fatal(err)
				}
				for res.Next() {
				}
				if err := res.Close(); err != nil {
					b.Fatal(err)
				}
			}
			drain(`UNWIND range(1, 20000) AS i CREATE (:Entity {nif: 'PT' + toString(500000000 + i),
			   names: ['Name ' + toString(i % 8000), ' NAME ' + toString((i * 7) % 8000), 'name ' + toString((i * 13) % 8000) + ' ']})`, nil)
			params := map[string]any{"limit": 200}
			drain(q, params)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				drain(q, params)
			}
		})
	}
}
