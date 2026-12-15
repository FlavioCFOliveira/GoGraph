package cypher

// pool_counters_bench_test.go — the per-site A/B for rmp #3183, which measured
// get/put/new utilisation counters on this package's sync.Pools (walkIDPool's
// were dropped on this benchmark's evidence). Each benchmark
// drives the real operation that acquires and releases one pool, on a graph small
// enough that the counter cost would show in ns/op:
//
//   - WalkMutatorNodeIDs → walkIDPool
//   - RefreshStatistics → statsNodeRefPool
//   - IndexedSet → commitNodeStates (an index-maintaining commit)
//
// rowCtxPool and the exec node-id chunk pool are measured by the existing
// BenchmarkRowCtxPool_* and BenchmarkCountRowsChunk_* benchmarks.
//
//	go test -run '^$' -bench 'BenchmarkPoolSite_' -benchmem ./cypher/
//
// Layer: short.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const poolSiteBenchNodes = 64

func poolSiteBenchGraph(b *testing.B) *lpg.Graph[string, float64] {
	b.Helper()
	g := lpgtest.StringFloat64(b)
	b.Cleanup(func() { _ = g.Close() })
	for i := range poolSiteBenchNodes {
		mustNode(b, g, fmt.Sprintf("n%d", i), "L", "k", int64(i))
	}
	return g
}

func BenchmarkPoolSite_WalkMutatorNodeIDs(b *testing.B) {
	g := poolSiteBenchGraph(b)
	n := 0
	fn := func(graph.NodeID) bool { n++; return true }
	b.ReportAllocs()
	for b.Loop() {
		pagedWalkNodeIDs(pagedOf(portCView(b, g)), fn)
	}
	if n == 0 {
		b.Fatal("the walk visited no node")
	}
}

func BenchmarkPoolSite_RefreshStatistics(b *testing.B) {
	e := NewEngine(poolSiteBenchGraph(b))
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if err := e.RefreshStatistics(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPoolSite_IndexedSet(b *testing.B) {
	e := NewEngine(poolSiteBenchGraph(b))
	run := func(q string) {
		res, err := e.RunAny(context.Background(), q, nil)
		if err != nil {
			b.Fatalf("RunAny(%q): %v", q, err)
		}
		if err := res.Close(); err != nil {
			b.Fatalf("Close(%q): %v", q, err)
		}
	}
	run("CREATE INDEX FOR (n:L) ON (n.k)")
	qs := [2]string{
		"MATCH (n:L {k: 1}) SET n.k = 1000",
		"MATCH (n:L {k: 1000}) SET n.k = 1",
	}
	run(qs[0])
	run(qs[1])
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		run(qs[i&1])
	}
}
