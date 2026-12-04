package exec

// engage_metrics.go — persistent engagement counters for the columnar and
// parallel operators (rmp #2123).
//
// Each counter moves ONCE per operator execution that took the path it names,
// never per row or per batch, so its cost on the no-op backend is one atomic
// load and an interface call per operator Init — invisible beside the operator's
// own work. They mirror cypher.exec.columnar_filter.batch, which until #2123 was
// the only persistent proof that a columnar path engaged; the others could be
// confirmed only by allocation A/B or a temporary probe.
//
//	cypher.exec.columnar_agg.engage              EagerAggregation drained its child column-major
//	cypher.exec.columnar_expand.engage           Expand ran its FillChunk (columnar) path
//	cypher.exec.columnar_hashjoin.engage         ColumnarHashJoin built its table column-major
//	cypher.exec.columnar_project.engage          ColumnarProject filled its first chunk (column-major output)
//	cypher.exec.columnar_limit.engage            ColumnarLimit filled its first chunk (LIMIT kept the chunk chain)
//	cypher.exec.parallel_aggregate.engage        ParallelAggregateScan dispatched its morsels
//	cypher.exec.parallel_aggregate.serial        ... and the governor's budget of 1 ran them inline
//	cypher.exec.parallel_count.engage            ParallelCountScan dispatched its morsels
//	cypher.exec.parallel_count.serial            ... with a budget of one worker
//	cypher.exec.parallel_scan_project.engage     ParallelScanProject dispatched its morsels
//	cypher.exec.parallel_scan_project.serial     ... with a budget of one worker
//	cypher.exec.allnodes_count.engage            AllNodesCountScan answered a count
//	cypher.exec.allnodes_count.fallback          ... by walking every live node, because the O(1) count declined
//
// A parallel operator over an EMPTY input dispatches nothing and is not counted:
// engagement means work was handed to the parallel machinery. The .serial
// counters are a subset of their .engage counters, so engage − serial is the
// number of executions that really ran more than one worker.

const (
	metricColumnarAggEngage         = "cypher.exec.columnar_agg.engage"
	metricColumnarExpandEngage      = "cypher.exec.columnar_expand.engage"
	metricColumnarHashJoinEngage    = "cypher.exec.columnar_hashjoin.engage"
	metricColumnarProjectEngage     = "cypher.exec.columnar_project.engage"
	metricColumnarLimitEngage       = "cypher.exec.columnar_limit.engage"
	metricParallelAggregateEngage   = "cypher.exec.parallel_aggregate.engage"
	metricParallelAggregateSerial   = "cypher.exec.parallel_aggregate.serial"
	metricParallelCountEngage       = "cypher.exec.parallel_count.engage"
	metricParallelCountSerial       = "cypher.exec.parallel_count.serial"
	metricParallelScanProjectEngage = "cypher.exec.parallel_scan_project.engage"
	metricParallelScanProjectSerial = "cypher.exec.parallel_scan_project.serial"
	metricAllNodesCountEngage       = "cypher.exec.allnodes_count.engage"
	metricAllNodesCountFallback     = "cypher.exec.allnodes_count.fallback"
)
