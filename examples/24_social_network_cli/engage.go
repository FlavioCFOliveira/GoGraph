package main

import (
	"io"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// engageCounters are the persistent engagement counters of the columnar and
// parallel Cypher operators (cypher/exec/engage_metrics.go, rmp #2123). The
// plandiff scenarios read them around each measured run, so the report says —
// from the module's own telemetry — which execution machinery each plan
// actually took, rather than leaving it to be inferred from the EXPLAIN text.
var engageCounters = [...]string{
	"cypher.exec.columnar_agg.engage",
	"cypher.exec.columnar_expand.engage",
	"cypher.exec.columnar_hashjoin.engage",
	"cypher.exec.columnar_project.engage",
	"cypher.exec.columnar_limit.engage",
	"cypher.exec.columnar_filter.batch",
	"cypher.exec.parallel_aggregate.engage",
	"cypher.exec.parallel_count.engage",
	"cypher.exec.parallel_scan_project.engage",
	"cypher.exec.allnodes_count.engage",
	"cypher.exec.allnodes_count.fallback",
}

// engageProbe is a metrics.Backend that tallies only the engagement counters, in
// fixed atomic slots: recording allocates nothing, so installing it around the
// allocation-sampled run does not perturb the allocation figure it sits beside.
// It is safe for concurrent use (parallel operators increment from workers).
type engageProbe struct {
	n [len(engageCounters)]atomic.Uint64
}

func (p *engageProbe) IncCounter(name string, delta uint64) {
	for i, c := range engageCounters {
		if c == name {
			p.n[i].Add(delta)
			return
		}
	}
}
func (p *engageProbe) ObserveLatency(string, time.Duration) {}
func (p *engageProbe) SetGauge(string, float64)             {}

// withEngageProbe runs fn with a fresh probe installed as the metrics backend
// and returns what it recorded. The backend is process-global, so plandiff runs
// one measured query at a time.
func withEngageProbe(fn func() error) (*engageProbe, error) {
	p := &engageProbe{}
	metrics.SetBackend(p)
	defer metrics.SetBackend(nil)
	return p, fn()
}

// writeEngagement writes one "# <prefix>.engage.<operator>=<n>" telemetry line
// per counter the probe saw move, plus "# <prefix>.engage.total=<n>". The
// operator key is the counter name without its "cypher.exec." prefix.
func writeEngagement(out io.Writer, prefix string, p *engageProbe) {
	var total uint64
	for i, c := range engageCounters {
		v := p.n[i].Load()
		if v == 0 {
			continue
		}
		total += v
		writeTelemetry(out, prefix+".engage."+c[len("cypher.exec."):], strconv.FormatUint(v, 10))
	}
	writeTelemetry(out, prefix+".engage.total", strconv.FormatUint(total, 10))
}
