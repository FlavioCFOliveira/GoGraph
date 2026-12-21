package cypher_test

// columnar_project_chunk_bench_test.go — allocation evidence for rmp #3175: a
// property projection over a filtered label scan (ColumnarProject over a
// ColumnarFilter over a NodeByLabelScan) took two DefaultChunkCapacity-row
// integer chunks from the node-scan chunk pool per statement — the projection's
// source batch and the filter's scratch — but returned only the filter's, so
// every statement allocated one fresh 32 KiB chunk.
//
// The shape is the schema-mutation read-back of the former deterministic simulator (removed in rmp #3723)
// (`MATCH (n:Person {name:'…'}) RETURN n.a, n.b, …`), run once per person per
// check. The Small arm is that regime (the fixed per-statement cost dominates);
// the Big arm spans several 4096-row batches.
//
//	go test -run=^$ -bench='BenchmarkColumnarProjectChunk' -benchmem -count=10 ./cypher/
//
// Every arm disables the parallel scan so the serial columnar drain is measured.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

func benchColumnarProjectChunk(b *testing.B, n int) {
	silenceBenchLogs(b)
	g := seedCountRowsChunkGraph(b, n)
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{DisableParallelScan: true})
	const q = "MATCH (m:Item) WHERE m.v = 3 RETURN m.v"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runDrain(b, eng, q)
	}
}

func BenchmarkColumnarProjectChunk_FilteredSmall(b *testing.B) { benchColumnarProjectChunk(b, 64) }
func BenchmarkColumnarProjectChunk_FilteredBig(b *testing.B) {
	benchColumnarProjectChunk(b, 20_000)
}
