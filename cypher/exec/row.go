// Package exec implements the Volcano-style executor for the Cypher query
// engine. It defines the [Operator] interface, the two batch layouts an operator
// can emit — the row-at-a-time [Row] and the column-major [Chunk] — and the
// pipeline driver [Drain].
//
// # Data model
//
// A [Row] is a slice of [expr.Value]: one tuple, one boxed value per column, in
// the operator's output-schema order. It is the layout every [Operator] speaks
// through [Operator.Next], and the only one an operator is required to support.
//
// A [Chunk] is the column-major (struct-of-arrays) execution batch an operator
// emits when it additionally implements [ChunkProducer]. It holds scalar columns
// in contiguous, unboxed, typed backings with a packed validity bitmap, and boxes
// only at the sink, so a columnar-aware consumer pays no per-cell interface box.
// [ChunkProducer] is an optional capability discovered by type assertion: an
// operator that does not implement it is drained row-at-a-time exactly as before.
// The [Chunk] documentation names the operators that produce and consume one.
//
// # Cancellation
//
// The context of a statement ends it for two reasons: the caller gave up, or a read of
// the store behind a value failed (internal/readfail). Its error is asked for once for a
// row, by the operator the row comes from (rmp #4184):
//
//   - It is born there: [Argument], [SingleRow], [StaticRows], [AllNodesScan],
//     [NodeByLabelScan], [PagedNodeScan], the index seeks, the relationship scans, the
//     count scans, [ProcedureCallOp], [ParallelScanProject].
//   - It leaves a buffer there: [Sort], [Top], [Eager], [EagerAggregation],
//     [ParallelAggregateScan], [HashJoin], [MergeActions]. Each also asks while it fills
//     the buffer, at least every 4096 rows.
//   - One row gives many, or many give one: [Unwind], the expansions, the shortest paths,
//     the apply family, the joins, [Distinct], [CountRows].
//   - It changes the store there: every write operator.
//
// These hand on what their child gives, one pull for each row, and rely on it: [Filter],
// [Project], [ColumnarProject], [Limit], [Skip], [UnionAll], [Union], [EntityCheck], and
// [ResultSet], which drives the plan. An operator that fills a [Chunk] asks for each batch.
//
// An operator that relies on its child asks once more when the child has no more rows, or
// when it stops pulling. A predicate or an item that could not read its node answers with a
// stand-in, so without that question the failure of the last row would pass for the end of
// the rows, and an operator above would compute on a part of them.
//
// # Concurrency
//
// Neither layout is safe for concurrent use, and neither is an [Operator]: each
// goroutine in a parallel pipeline segment owns its own operator tree and its own
// batches.
package exec

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// ─────────────────────────────────────────────────────────────────────────────
// Row
// ─────────────────────────────────────────────────────────────────────────────

// Row is a single tuple in the pipeline: a slice of [expr.Value] whose positions
// correspond to the operator's output schema.
//
// The row [Operator.Next] writes into out is valid only until the next call to
// Next on that operator: a producer may reuse the same backing slice across
// calls. A consumer that retains rows past the call that produced them therefore
// copies them — as [Drain], and the pipeline breakers that buffer their input
// ([Eager], [Distinct], [Sort], [Top], [HashJoin]) all do.
type Row []expr.Value
