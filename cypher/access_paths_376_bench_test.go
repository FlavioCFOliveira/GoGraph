package cypher_test

// access_paths_376_bench_test.go — A/B witnesses for the access-path batch of
// sprint #376: the stable min-label residual (rmp #2390) and the catalog-epoch
// access-path memo (rmp #3099). Both use the exported API only, so the same file
// measures the code before and after the change.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func benchSetup(b *testing.B, qs ...string) *cypher.Engine {
	b.Helper()
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	for _, q := range qs {
		res, err := eng.RunAny(context.Background(), q, nil)
		if err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		_ = res.Close()
	}
	return eng
}

func benchRun(b *testing.B, eng *cypher.Engine, q string, params map[string]any) {
	b.Helper()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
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
}

// BenchmarkMinLabelReanchorExecution drives the min-label re-anchor of a
// multi-label pattern on every execution of one cached plan (rmp #2390).
func BenchmarkMinLabelReanchorExecution(b *testing.B) {
	eng := benchSetup(b,
		`UNWIND range(1, 64) AS i CREATE (:Person {name: 'p' + toString(i), age: i})`,
		`UNWIND range(1, 8) AS i CREATE (:Person:Admin {name: 'a' + toString(i), age: i})`)
	benchRun(b, eng, `MATCH (n:Person:Admin) WHERE n.age > 1 RETURN n.name AS name`, nil)
}

// BenchmarkAccessPathUncoveredSelection executes a cached point read on an
// unindexed property of a label whose other properties are indexed, so every
// execution asks each access-path builder and every one declines (rmp #3099).
func BenchmarkAccessPathUncoveredSelection(b *testing.B) {
	eng := benchSetup(b,
		`UNWIND range(1, 256) AS i CREATE (:P {name: 'n' + toString(i), code: 'c' + toString(i), age: i})`,
		`CREATE INDEX p_name FOR (n:P) ON (n.name)`,
		`CREATE INDEX p_code FOR (n:P) ON (n.code)`,
		`CREATE INDEX FOR (n:P) ON (n.name) OPTIONS {indexType:'btree'}`)
	benchRun(b, eng, `MATCH (p:P) WHERE p.age = $a RETURN p.name AS name`, map[string]any{"a": int64(7)})
}
