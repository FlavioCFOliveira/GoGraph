package cypher

// stats_build.go — the off-write-path statistics rebuild scan (tasks #2097 /
// #2098, design docs/statistics-design.md §2). [Engine.RefreshStatistics] is the
// single, explicit entry point: it reads a bounded block sample of the store at
// one pinned snapshot ([Engine.refreshPagedStatistics]), builds fresh NDV / MCV /
// equi-depth-histogram estimators per (label, property), stamps each with the current
// generation and the exact live label count (g0, N0), and publishes them in one
// atomic snapshot swap. It spawns no goroutine — absence or staleness of a
// statistic is harmless (a consumer falls back to its exact-count plan), so a
// bounded, caller-driven rebuild is preferred over any background worker.

import (
	"context"
	"sort"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
)

// RefreshStatisticsLocked is [Engine.RefreshStatistics] for a caller inside query
// execution — specifically db.stats.refresh() (#2196).
//
// It exists because query execution used to run inside Graph.View, a non-re-entrant
// read barrier, so the in-query caller needed an entry point that took no barrier. rmp
// #2344 removed Graph.View, and neither entry point takes a barrier now: both sample
// the store at one pinned snapshot through [Engine.refreshPagedStatistics]. It also
// publishes the result and resets the misestimate set, as RefreshStatistics does.
func (e *Engine) RefreshStatisticsLocked(ctx context.Context) error {
	if err := e.refuseClosed(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return errNotPagedEngine
	}
	return storeerr.Map(e.refreshPagedStatistics(ctx, pg))
}

// RefreshStatistics rebuilds the planner statistics for every (label, property)
// pair currently present on a live node, publishing a fresh snapshot atomically.
// It is the explicit maintenance entry point: statistics are best-effort and never
// maintained by a background goroutine, so a caller (a maintenance task, a
// scheduled job, or a test) drives the rebuild.
//
// The refresh takes no barrier and does not block writers: it reads a bounded
// block sample of the store at one pinned snapshot, persisted before it is
// published ([Engine.refreshPagedStatistics]).
//
// Statistics built here DO change plans, as of rmp #2766. The disjoint-component
// reorder ([computeReorderSwaps]) reads them to estimate how many rows a filtered
// component emits — `(a:A {x: 1})` as an arm of a Cartesian — and drives the join
// with the cheaper side accordingly. A refresh also samples the relationships by type and
// label of their ends ([buildRelStatistics]). The anchor swap ([computeAnchorSwaps]) needs
// that to walk a relationship from its cheaper end; without a fresh one it takes a sample of its own,
// which is smaller (rel_sample.go). This part is not persisted. The EXPLAIN / PROFILE renderers read
// all of them for display only. A refresh can therefore change the drive order of a
// disjoint join and the end a relationship is walked from, never a result. It honours context cancellation, returning
// ctx.Err() without publishing a partial snapshot. Once the store began to close
// it is refused with an error matching [lpg.ErrClosed].
func (e *Engine) RefreshStatistics(ctx context.Context) error {
	if err := e.refuseClosed(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A bounded block sample, persisted before it is published
	// (refreshPagedStatistics).
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return errNotPagedEngine
	}
	return storeerr.Map(e.refreshPagedStatistics(ctx, pg))
}

// statsFreqCell is one distinct value and its exact row count within a
// (label, property) accumulator. Values that fold to the same equivalence hash
// are chained and disambiguated by expr.Equivalent, so a hash collision never
// merges two distinct values.
type statsFreqCell struct {
	value expr.Value
	count int64
	// page is the last page on which the value was met, and onPage how often on that one.
	page   uint64
	onPage int64
}

// statsAccum accumulates the raw material for one (label, property)'s estimators
// during the scan: the running NDV sketch and the exact per-value frequencies
// (which feed both the MCV top-k and the equi-depth histograms). It is built
// single-threaded during the scan and consumed once at finalisation.
type statsAccum struct {
	ndv  *stats.HLL
	freq map[uint64][]statsFreqCell
	// page is the page being read, and fullest the most equal values met on one page.
	page    uint64
	fullest int64
}

func newStatsAccum() *statsAccum {
	return &statsAccum{ndv: stats.NewHLL(), freq: make(map[uint64][]statsFreqCell)}
}

// feed folds one present property value into the accumulator. Every non-null
// value updates the NDV sketch (NaN included — it is a distinct value). NaN is
// excluded from the frequency table, because it drives neither an equality match
// (= NaN is false) nor a range numerator (a range predicate yields null on NaN).
func (a *statsAccum) feed(v expr.Value) {
	h := expr.EquivalentHash(v)
	a.ndv.Insert(h)
	if isNaNValue(v) {
		return
	}
	chain := a.freq[h]
	for i := range chain {
		c := &chain[i]
		if !statsEquivalent(c.value, v) {
			continue
		}
		c.count++
		if c.page != a.page {
			c.page, c.onPage = a.page, 0
		}
		c.onPage++
		a.fullest = max(a.fullest, c.onPage)
		return
	}
	a.freq[h] = append(chain, statsFreqCell{value: v, count: 1, page: a.page, onPage: 1})
	a.fullest = max(a.fullest, 1)
}

// finalize turns the accumulator into an immutable Stats bundle: the exact top-k
// MCV (min-heap over the frequencies), one equi-depth histogram per comparable
// value-domain with the MCV values isolated into singleton buckets, and the
// (g0, N0) stamp.
func (a *statsAccum) finalize(generation uint64, labelCount int64) *stats.Stats[expr.Value] {
	// Flatten the frequency table into MCV entries and select the exact top-k.
	var entries []stats.MCVEntry[expr.Value]
	for h, chain := range a.freq {
		for i := range chain {
			entries = append(entries, stats.MCVEntry[expr.Value]{
				Value: chain[i].value,
				Hash:  h,
				Count: chain[i].count,
			})
		}
	}
	mcv := stats.BuildTopK(entries, statsMCVSize)

	// The MCV values are the heavy values the histogram isolates into singleton
	// buckets so the 1/B bound survives skew (design §1). Over-isolating on a hash
	// collision is harmless (one extra singleton bucket, still correct).
	heavy := make(map[uint64]struct{}, mcv.Len())
	for _, ent := range mcv.Entries() {
		heavy[ent.Hash] = struct{}{}
	}
	isHeavy := func(v expr.Value) bool {
		_, ok := heavy[expr.EquivalentHash(v)]
		return ok
	}

	// Partition the distinct values by comparable domain and build one histogram
	// each. NaN is already absent from freq, so a numeric histogram never counts a
	// row a range predicate would yield null on (design §5.2).
	byDomain := map[stats.Domain][]statsFreqCell{}
	for _, chain := range a.freq {
		for i := range chain {
			if dom, ok := statsDomainOf(chain[i].value); ok {
				byDomain[dom] = append(byDomain[dom], chain[i])
			}
		}
	}
	hists := make(map[stats.Domain]*stats.Histogram[expr.Value], len(byDomain))
	for dom, cells := range byDomain {
		sort.Slice(cells, func(i, j int) bool {
			return statsCompare(cells[i].value, cells[j].value) < 0
		})
		values := make([]expr.Value, len(cells))
		freqs := make([]int64, len(cells))
		for i := range cells {
			values[i] = cells[i].value
			freqs[i] = cells[i].count
		}
		hists[dom] = stats.BuildEquiDepth(values, freqs, statsHistogramBuckets, isHeavy)
	}

	return stats.NewStats(stats.Input[expr.Value]{
		NDV:        a.ndv,
		MCV:        mcv,
		Histograms: hists,
		Generation: generation,
		LabelCount: labelCount,
		Buckets:    statsHistogramBuckets,
	})
}
