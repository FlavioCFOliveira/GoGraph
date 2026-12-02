package cypher_test

// count_inexact_bench_test.go — rmp #3195 evidence: a bare count above the
// parallel threshold while another transaction holds an uncommitted CREATE, so the
// count store cannot answer the reader's snapshot and AllNodesCountScan walks every
// node through the parallel count reduce. Compared against 5febaa9b, where the
// parallel count reduce served this query directly:
//
//	GOGRAPH_FSYNC_LATENCY=off go test -run=^$ -bench=BenchmarkCountInexactCounter \
//	    -benchmem -count=5 -cpu=10 ./cypher/
//
// Layer: short.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func BenchmarkCountInexactCounter_Big(b *testing.B) {
	silenceBenchLogs(b)
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < benchBigN; i++ {
		if err := g.AddNode("n" + itoaBench(i)); err != nil {
			b.Fatalf("AddNode: %v", err)
		}
	}
	g.ReclaimNow()
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{ParallelScanThreshold: 1})

	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		b.Fatalf("BeginTx: %v", err)
	}
	b.Cleanup(func() { _ = tx.Rollback() })
	r, err := tx.Exec("CREATE (x {v: 1})", nil)
	if err != nil {
		b.Fatalf("uncommitted CREATE: %v", err)
	}
	for r.Next() {
	}
	if err := r.Err(); err != nil {
		b.Fatalf("uncommitted CREATE drain: %v", err)
	}
	_ = r.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		runDrain(b, eng, "MATCH (n) RETURN count(*) AS c")
	}
}
