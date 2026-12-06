package cypher

// query_metrics.go — query-level series (rmp #2201).
//
// One QUERY is one statement submitted through a statement entry point:
// [Engine.Run] (and [Session.Run], [Engine.RunAny]'s read route), the
// autocommit write path behind [Engine.RunInTx] and [Session.RunInTx] (and the
// write routes of RunAny / RunInTxAny), and [ExplicitTx.Exec] /
// [ExplicitTx.ExecAny]. Each is counted exactly once, at the outermost of those
// entry points it passes through; EXPLAIN-only diagnostics ([Engine.Explain],
// [Engine.Profile] and their table forms) are not queries and are not counted.
// A statement refused before submission — a parameter that [BindParams] cannot
// bind in an *Any entry point — never reaches an entry point and is not counted.
//
// The series, each labelled api="run" | "run_in_tx" | "explicit_tx":
//
//	cypher.query.started    counter   statements entered
//	cypher.query.completed  counter   statements that returned a Result whose Err() is nil
//	cypher.query.failed     counter   statements that returned an error, or a Result whose Err() is non-nil
//	cypher.query.latency    histogram entry to return (parse, plan, execute, materialise)
//	cypher.query.rows       counter   rows materialised by completed statements
//
// started == completed + failed once no statement is in flight. Results are
// materialised before the entry point returns, so the outcome and the row count
// are final at that moment; a later Result.Close error is the transaction's,
// not the statement's, and is not attributed here.
//
// Cost on the no-op backend: three labelled emissions and a time.Now pair per
// statement, no allocation — a statement's own parse and plan are several
// orders of magnitude larger.

import (
	"time"

	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Query-level series names; see the file comment.
const (
	metricQueryStarted   = "cypher.query.started"
	metricQueryCompleted = "cypher.query.completed"
	metricQueryFailed    = "cypher.query.failed"
	metricQueryLatency   = "cypher.query.latency"
	metricQueryRows      = "cypher.query.rows"
)

// queryAPI indexes the closed set of statement entry points a query is
// attributed to.
type queryAPI uint8

const (
	queryAPIRun queryAPI = iota
	queryAPIRunInTx
	queryAPIExplicitTx
	queryAPICount
)

// queryAPILabels holds the label set of each entry point, built once so an
// emission allocates nothing.
var queryAPILabels = [queryAPICount]cmetrics.Labels{
	queryAPIRun:        cmetrics.NewLabels(cmetrics.Label{Name: "api", Value: "run"}),
	queryAPIRunInTx:    cmetrics.NewLabels(cmetrics.Label{Name: "api", Value: "run_in_tx"}),
	queryAPIExplicitTx: cmetrics.NewLabels(cmetrics.Label{Name: "api", Value: "explicit_tx"}),
}

// queryObservation brackets one statement. It is a value held in the entry
// point's frame; it is not shared between goroutines.
type queryObservation struct {
	start time.Time
	api   queryAPI
}

// beginQuery counts a statement as started and starts its clock.
func beginQuery(api queryAPI) queryObservation {
	cmetrics.IncCounterLabelled(metricQueryStarted, queryAPILabels[api], 1)
	return queryObservation{start: time.Now(), api: api}
}

// end records the statement's latency and outcome. The entry point calls it from
// a deferred closure over its named results, so it sees their final values,
// including an error set by a panic-recovery defer.
func (q queryObservation) end(res *Result, err error) {
	ls := queryAPILabels[q.api]
	cmetrics.ObserveLatencyLabelled(metricQueryLatency, ls, time.Since(q.start))
	if err != nil || res == nil || res.Err() != nil {
		cmetrics.IncCounterLabelled(metricQueryFailed, ls, 1)
		return
	}
	cmetrics.IncCounterLabelled(metricQueryCompleted, ls, 1)
	if n := res.matRecords; n > 0 {
		cmetrics.IncCounterLabelled(metricQueryRows, ls, uint64(n))
	}
}
