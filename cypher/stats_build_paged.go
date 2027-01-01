package cypher

// stats_build_paged.go — the statistics refresh of the paged engine (sprint 382
// task 3443, catalogue need N60; docs/storage-format-v1.md §12.8). Beside the
// current engine's full scan in stats_build.go (decision D16a: built beside,
// switched later), it builds the same per-(label, property) bundles from a
// bounded BLOCK SAMPLE of the node store read at one pinned snapshot through
// the store/kernel cursors, instead of walking every node:
//
//   - pages are chosen by Knuth's selection sampling (Algorithm S, TAOCP vol. 2
//     §3.4.2), in ascending page order, as PostgreSQL REL_18_7 ANALYZE chooses
//     blocks (src/backend/commands/analyze.c acquire_sample_rows, BlockSampler
//     in src/backend/utils/misc/sampling.c); every live node of a chosen page is
//     read, so no second-stage reservoir is needed — the page bound already
//     bounds the rows;
//   - each chosen page is read with kernel.NodeCursor.Scan over the page's id
//     range, which recycles its frames through the scan's pagecache BulkRead
//     ring (task 3403) instead of flooding the shared cache;
//   - N0, each label's live count, is the durable count store's exact count at
//     the same snapshot (kernel.CountCursor, decision D24); frequencies of a
//     sampled store are scaled by N0 / sampled rows of the label, so MCV counts
//     and histogram depths estimate the population. When every page is read
//     the counts are exact and nothing is scaled;
//   - g0 is the snapshot's start timestamp: the paged engine has no CSR
//     topology generation, and no consumer reads g0 beyond display.
//
// It spawns no goroutine and honours ctx between pages.

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedStatsDefaultMaxPages is the default bound on the node record pages one
// paged refresh reads: 1 024 pages of record.NodeSlotsPerPage (127) slots,
// about 130 000 nodes and 16 MiB of node pages. PostgreSQL samples 300 ×
// default_statistics_target = 30 000 rows per table; the larger default here
// covers many labels with one sample. UNMEASURED: to be confirmed by the
// benchmark tasks.
const pagedStatsDefaultMaxPages = 1024

// statsValueConverter maps expr.Value to and from the stored property values
// of a statistics bundle (stats.ValueConverter). It is stateless and safe for
// concurrent use.
type statsValueConverter struct{}

// ToProperty implements stats.ValueConverter.
func (statsValueConverter) ToProperty(v expr.Value) (lpg.PropertyValue, bool) {
	return exprValueToLPGProp(v)
}

// FromProperty implements stats.ValueConverter.
func (statsValueConverter) FromProperty(pv lpg.PropertyValue) expr.Value {
	return lpgPropToExpr(pv)
}

// pagedStatsSource is the paged store a statistics refresh reads and writes.
// Kernel, NodeIDs and Store are required.
//
// A pagedStatsSource is a plain value; it is not safe for concurrent mutation,
// and the objects it names are safe for concurrent use.
type pagedStatsSource struct {
	// Kernel opens the node, property and count cursors.
	Kernel *kernel.Kernel
	// NodeIDs is the node id allocator; its high-water bounds the node pages
	// the sample is drawn from.
	NodeIDs *pagefile.IDAllocator
	// Store persists the refreshed set (one generation swap of the STATS
	// tree, sprint DECISION 545) and then publishes it.
	Store *stats.Store[expr.Value]
	// MaxPages bounds the node record pages one refresh reads; 0 means
	// pagedStatsDefaultMaxPages.
	MaxPages int
}

// pagedStatsReport describes one paged refresh. It is a plain value.
type pagedStatsReport struct {
	// TotalPages is the number of node record pages below the high-water.
	TotalPages uint64
	// PagesRead is the number of node record pages sampled.
	PagesRead uint64
	// NodesSampled is the number of live nodes read on those pages.
	NodesSampled uint64
	// OutOfLineSkipped counts property values stored out of line (§8.4),
	// which the refresh does not read.
	OutOfLineSkipped uint64
	// Scaled reports whether the store was sampled (PagesRead < TotalPages),
	// so MCV counts and histogram depths are estimates scaled to N0; every
	// bundle of such a refresh is marked stats.Stats.Sampled (bundleFlags
	// SAMPLED, §12.8).
	Scaled bool
	// samples has, for a store that was sampled, what the bounds of an equality need
	// (stats_sample_bound.go).
	samples sampledColumns
}

// refreshStatisticsPaged rebuilds the planner statistics of the paged store at
// snapshot s, then persists them and publishes them into c through
// src.Store.ReplaceStats, in that order: a failed or cancelled refresh
// persists and publishes nothing, and the statistics already persisted and
// published stay. Persisting is one generation swap (all-or-nothing on disk,
// record.StatsStore.Replace); an error wrapping record.ErrStatsCleanup means
// the new set was persisted and published and only the retirement of the
// replaced generation is pending.
//
// # Page-read bound
//
// The refresh reads at most min(MaxPages, TotalPages) node record pages
// (MaxPages defaults to pagedStatsDefaultMaxPages), each through a BulkRead
// ring, so it reads at most MaxPages × record.NodeSlotsPerPage nodes. For each
// node it reads, it additionally reads that node's own label list and
// property block when they are stored out of the slot (a dynamic run or a
// chain); out-of-line property VALUES are never read (counted in
// OutOfLineSkipped). For each label found it reads one count-store counter.
// No other page of the node, relationship or index stores is read: the
// refresh never materialises the graph.
//
// # Memory bound
//
// The accumulators hold at most one frequency cell per sampled non-null
// inline value, so memory is O(MaxPages × NodeSlotsPerPage × properties per
// node) and is released when the call returns; the published set is bounded by
// the (label, property) pairs found.
//
// # Concurrency
//
// It spawns no goroutine and takes no lock on any read path: it reads at the
// caller's pinned snapshot s, which the caller keeps registered for the
// duration of the call, so concurrent writers are neither blocked nor seen.
// It honours ctx between pages and returns ctx.Err() without persisting or
// publishing. Concurrent refreshes are safe: their persist-and-publish steps
// serialise in src.Store, so the set published last is the set persisted
// last.
func refreshStatisticsPaged(ctx context.Context, src *pagedStatsSource, s mvcc.Snapshot, c *statsCollector) (pagedStatsReport, error) {
	if src == nil || src.Kernel == nil || src.NodeIDs == nil || src.Store == nil || c == nil {
		return pagedStatsReport{}, fmt.Errorf("cypher: paged statistics refresh: incomplete source")
	}
	if err := ctx.Err(); err != nil {
		return pagedStatsReport{}, err
	}
	set, rep, err := buildPagedStats(ctx, src, s)
	if err != nil {
		return rep, err
	}
	if err := src.Store.ReplaceStats(ctx, c, set); err != nil {
		return rep, fmt.Errorf("cypher: paged statistics refresh: %w", err)
	}
	return rep, nil
}

// buildPagedStats draws the page sample and builds the statistics set.
func buildPagedStats(ctx context.Context, src *pagedStatsSource, s mvcc.Snapshot) (map[stats.Key]*stats.Stats[expr.Value], pagedStatsReport, error) {
	var rep pagedStatsReport
	maxPages := uint64(pagedStatsDefaultMaxPages)
	if src.MaxPages > 0 {
		maxPages = uint64(src.MaxPages)
	}
	hw := src.NodeIDs.HighWater()
	rep.TotalPages = hw / record.NodeSlotsPerPage
	if hw%record.NodeSlotsPerPage != 0 {
		rep.TotalPages++
	}
	want := min(maxPages, rep.TotalPages)
	rep.Scaled = want < rep.TotalPages

	byKey := make(map[stats.Key]*statsAccum)
	rows := make(map[uint32]int64) // sampled nodes per label
	skipped := make(map[stats.Key]int64)

	nc := src.Kernel.NodeCursor()
	defer nc.Close()
	pc := src.Kernel.PropertyCursor()
	defer pc.Close()
	var labels []uint32

	// Algorithm S: page p is chosen with probability (want − chosen) /
	// (TotalPages − p), which yields exactly want pages, uniformly, ascending.
	// The generator is seeded from the snapshot so a refresh is reproducible.
	rng := rand.New(rand.NewPCG(s.StartTS, hw)) //nolint:gosec // G404: sampling, not security
	var chosen uint64
	for p := uint64(0); p < rep.TotalPages && chosen < want; p++ {
		if rep.Scaled && rng.Uint64N(rep.TotalPages-p) >= want-chosen {
			continue
		}
		chosen++
		if err := ctx.Err(); err != nil {
			return nil, rep, err
		}
		from := p * record.NodeSlotsPerPage
		nc.Scan(ctx, s, from, from+record.NodeSlotsPerPage)
		for nc.Next() {
			var err error
			if labels, err = nc.Labels(labels[:0]); err != nil {
				return nil, rep, fmt.Errorf("cypher: statistics sample, node %d labels: %w", nc.ID(), err)
			}
			rep.NodesSampled++
			if len(labels) == 0 {
				continue
			}
			for _, l := range labels {
				rows[l]++
			}
			if err := nc.Properties(pc); err != nil {
				return nil, rep, fmt.Errorf("cypher: statistics sample, node %d properties: %w", nc.ID(), err)
			}
			for pc.Next() {
				if pc.OutOfLine() {
					rep.OutOfLineSkipped++
					for _, l := range labels {
						skipped[stats.Key{Label: l, Prop: pc.Key()}]++
					}
					continue
				}
				pv, err := pc.Value()
				if err != nil {
					return nil, rep, fmt.Errorf("cypher: statistics sample, node %d property %d: %w", nc.ID(), pc.Key(), err)
				}
				v := lpgPropToExpr(pv)
				if expr.IsNull(v) {
					continue
				}
				prop := pc.Key()
				for _, l := range labels {
					k := stats.Key{Label: l, Prop: prop}
					acc := byKey[k]
					if acc == nil {
						acc = newStatsAccum()
						byKey[k] = acc
					}
					acc.page = p
					acc.feed(v)
				}
			}
			if err := pc.Err(); err != nil {
				return nil, rep, fmt.Errorf("cypher: statistics sample, node %d property block: %w", nc.ID(), err)
			}
		}
		if err := nc.Err(); err != nil {
			return nil, rep, fmt.Errorf("cypher: statistics sample, page %d: %w", p, err)
		}
		rep.PagesRead++
	}

	// N0 per label from the count store at the same snapshot. A counter that
	// declines (its RAM log was trimmed above s, D24) is estimated from the
	// sample instead of taking the exact path, which would scan the store.
	cc := src.Kernel.Counts(s, nil)
	labelN := make(map[uint32]int64, len(rows))
	for l, r := range rows {
		n, ok, err := cc.Nodes(ctx, l)
		if err != nil {
			return nil, rep, fmt.Errorf("cypher: statistics, count of label %d: %w", l, err)
		}
		if !ok {
			n = r
			if rep.Scaled && rep.PagesRead > 0 {
				n = scaleCount(r, float64(rep.TotalPages)/float64(rep.PagesRead))
			}
		}
		labelN[l] = n
	}

	out := make(map[stats.Key]*stats.Stats[expr.Value], len(byKey))
	if rep.Scaled {
		rep.samples = make(sampledColumns, len(byKey))
	}
	for k, acc := range byKey {
		factor := 1.0
		if rep.Scaled {
			if r := rows[k.Label]; r > 0 {
				factor = max(factor, float64(labelN[k.Label])/float64(r))
				acc.scale(factor)
			}
		}
		st := acc.finalize(s.StartTS, labelN[k.Label])
		if rep.Scaled {
			st = st.AsSampled()
			rep.samples[st] = sampledColumn{
				pages: rep.PagesRead, total: rep.TotalPages, factor: factor,
				fullest: acc.fullest, outside: acc.mostOutside(st.MCV, factor), skipped: skipped[k],
			}
		}
		out[k] = st
	}
	return out, rep, nil
}

// mostOutside returns the largest number of nodes of the sample that a value outside mcv can have, where the counts of
// mcv are those of the sample times factor: that of its last entry, or 0 when it holds every value.
func (a *statsAccum) mostOutside(mcv *stats.MCVList[expr.Value], factor float64) int64 {
	distinct := 0
	for _, chain := range a.freq {
		distinct += len(chain)
	}
	if es := mcv.Entries(); len(es) < distinct && len(es) > 0 {
		return int64(math.Round(float64(es[len(es)-1].Count) / factor))
	}
	return 0
}

// scale multiplies every frequency of the accumulator by f, the ratio of a
// label's population to its sampled rows, so the MCV counts and histogram
// depths built from it estimate the population. A sampled value keeps a count
// of at least one; the NDV sketch is left as sampled (a lower bound of the
// population's distinct values).
func (a *statsAccum) scale(f float64) {
	if f <= 1 || math.IsNaN(f) || math.IsInf(f, 0) {
		return
	}
	for h, chain := range a.freq {
		for i := range chain {
			chain[i].count = scaleCount(chain[i].count, f)
		}
		a.freq[h] = chain
	}
}

// scaleCount returns round(n × f), at least 1 for a positive n and saturated
// at math.MaxInt64.
func scaleCount(n int64, f float64) int64 {
	x := math.Round(float64(n) * f)
	switch {
	case x >= math.MaxInt64:
		return math.MaxInt64
	case x < 1 && n > 0:
		return 1
	default:
		return int64(x)
	}
}
