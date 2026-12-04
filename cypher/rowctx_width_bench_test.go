package cypher_test

// rowctx_width_bench_test.go — the row-path cost of variable binding across
// schema widths (rmp #2210 criterion 2, rmp #2876).
//
// Each width w runs one query whose every row binds w+1 variables and evaluates a
// predicate and a projection over them through the row-at-a-time path. The file
// uses only the public API, so the SAME benchmark runs unchanged on the tree
// before and after the change, which is what an A/B needs:
//
//	GOGRAPH_FSYNC_LATENCY=off go test -run '^$' -bench 'BenchmarkRowCtx' -benchmem -count 10 ./cypher/
//
// Layer: short (benchmarks run only when asked for).

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// rowCtxBenchRows is the row count of every width query: large enough that the
// per-row binding dominates the fixed per-query cost, small enough to keep one
// iteration in the low milliseconds.
const rowCtxBenchRows = 4096

// rowCtxWidthQuery returns the query binding width+1 variables per row: x and
// v1..vwidth. The WHERE reads the first and the last of them and the RETURN
// folds all of them, so every binding is read.
func rowCtxWidthQuery(width int) string {
	var with, sum strings.Builder
	sum.WriteString("x")
	for i := 1; i <= width; i++ {
		fmt.Fprintf(&with, ", x + %d AS v%d", i, i)
		fmt.Fprintf(&sum, " + v%d", i)
	}
	return fmt.Sprintf("UNWIND range(1, %d) AS x WITH x%s WHERE x %% 3 <> 0 AND v%d > x RETURN sum(%s) AS s",
		rowCtxBenchRows, with.String(), width, sum.String())
}

func runRowCtxBench(b *testing.B, eng *cypher.Engine, q string) {
	b.Helper()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := eng.Run(ctx, q, nil)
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
}

func BenchmarkRowCtxWidth(b *testing.B) {
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	for _, w := range []int{1, 2, 4, 8, 16, 32} {
		b.Run(fmt.Sprintf("w=%d", w), func(b *testing.B) { runRowCtxBench(b, eng, rowCtxWidthQuery(w)) })
	}
}

// BenchmarkRowCtxComprehension measures the evaluation-time binding path: a list
// comprehension and a reduce per row, whose iteration variables never have a
// plan-time slot.
func BenchmarkRowCtxComprehension(b *testing.B) {
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	q := fmt.Sprintf("UNWIND range(1, %d) AS x WITH x, x + 1 AS y RETURN sum(size([e IN [x, y, 3] WHERE e > 1 | e * y]) + reduce(a = 0, e IN [x, y] | a + e)) AS s", rowCtxBenchRows)
	runRowCtxBench(b, eng, q)
}

// BenchmarkRowCtxNodeFilter measures the gated (pooled) binding path over nodes: a
// filter and a projection reading node properties.
func BenchmarkRowCtxNodeFilter(b *testing.B) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	ctx := context.Background()
	res, err := eng.RunInTx(ctx, fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:P {a: i, b: i %% 7})", rowCtxBenchRows), nil)
	if err != nil {
		b.Fatal(err)
	}
	for res.Next() {
	}
	_ = res.Close()
	q := "MATCH (n:P) WHERE n.a % 3 = 0 OR n.b = 2 RETURN sum(n.a * n.b + n.a) AS s"
	runRowCtxBench(b, eng, q)
}
