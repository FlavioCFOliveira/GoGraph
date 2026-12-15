package paged

// writemetrics.go — the write-side MVCC gauges of the store (D575).

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// conflictStoreSeries[i] is the cumulative per-store conflict gauge for bucket
// i. The names are built once (rmp #2312): publishing runs on every metrics
// pass, and concatenating them there allocated on every pass.
var conflictStoreSeries = func() [mvcc.ConflictStoreCount]string {
	var gauges [mvcc.ConflictStoreCount]string
	for i := range mvcc.ConflictStoreCount {
		gauges[i] = "lpg.mvcc.conflicts.total.store." + mvcc.ConflictStoreMetric(i)
	}
	return gauges
}()

// publishWriteCounts publishes w as the lpg.mvcc.writers.active,
// lpg.mvcc.commits, lpg.mvcc.aborts, lpg.mvcc.conflicts.total,
// lpg.mvcc.conflict_rate and lpg.mvcc.conflicts.total.store.<store> gauges
// through the module's metrics backend. It allocates nothing. Safe for
// concurrent use.
func publishWriteCounts(w *mvcc.WriteCounts) {
	metrics.SetGauge("lpg.mvcc.writers.active", float64(w.Writers))
	metrics.SetGauge("lpg.mvcc.commits", float64(w.Commits))
	metrics.SetGauge("lpg.mvcc.aborts", float64(w.Aborts))
	// The totals are gauges published from the same sample as the commit
	// count, so an operator can divide the two without racing two scrapes.
	metrics.SetGauge("lpg.mvcc.conflicts.total", float64(w.Conflicts))
	metrics.SetGauge("lpg.mvcc.conflict_rate", w.ConflictRate())
	for i := range w.ByStore {
		metrics.SetGauge(conflictStoreSeries[i], float64(w.ByStore[i]))
	}
}
