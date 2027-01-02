package cypher

// stats_sample_bound.go — how many rows an equality (rmp #4153) or a range (rmp #4269) can have, from a sample of
// the nodes.
//
// Above pagedStatsDefaultMaxPages (1,024) pages of nodes, [buildPagedStats] reads a part of the pages. The
// number of nodes with one value is then an estimate, and the average over the values that the sample did
// not see says nothing of one of them. A decision needs an interval.
//
// # How the sample is drawn
//
// Of the M pages of nodes, m are chosen by Algorithm S: every set of m pages is as likely as any other. All
// nodes of a chosen page are read. So the unit of the draw is the page, not the node: nodes that were made
// together lie together, and a value that 1,000 neighbouring nodes have is on 8 pages, which a sample of
// one page in eight misses one time in three.
//
// # The interval
//
// Let K nodes have the value, K_p of them on page p, and let no page have more than g of them. The sample sees c,
// the sum of K_p over its pages, with the mean u = K·m/M. Let L = ln(1/a). Then, each but for a probability of a,
//
//	K <= (c + d)·M/m  and  K >= (c - d)·M/m,  where  d = g·L + sqrt(g·L·(g·L + 2c))
//
// Upper end. For m draws WITH replacement the sum has independent terms X >= 0 with the sum of the second moments
// m·sum(K_p²)/M <= g·u. So P(c <= u - t) <= exp(-t²/(2·g·u)) (Maurer 2003, theorem 1). Both this bound and that
// of Bernstein below come from the mean of a convex function of the sum, which is no larger for draws WITHOUT
// replacement (Hoeffding 1963, theorem 4). With t = sqrt(2·g·u·L), c > u - sqrt(2·g·L·u) but for a probability of a. Solved for
// u, that is u < c + d.
//
// Lower end. P(c >= u + sqrt(2·g·u·L) + g·L/3) <= a (Bernstein; the variance is at most g·u and no term exceeds
// its mean by more than g). If u < c - d, then u < c, and c > u + d >= u + g·L + sqrt(2·g·L·c) is beyond that.
//
// Both hold for every M, m, c and g, without an approximation for large samples. With a = 1/40
// and for any one value, at least 95 of 100 samples give an interval that holds.
//
// # What g is
//
//   - [record.NodeSlotsPerPage] (127), the nodes of a page. This assumes nothing of where the nodes are.
//   - fullest, the most nodes with one value that the sample met on one page, over all values of the property. This
//     ASSUMES that no page of the store, read or not, has more nodes with the value than that. The assumption can fail, and then
//     the interval holds less often than stated:
//     for a value that the sample did not see, when the values of the property are all different, but for one that
//     1,000 neighbours have, and the sample misses all of them;
//     for a value that it did see, when one node on each of many pages has it and all 127 on a few that the sample
//     misses.
//     No sample can exclude that, so the bound without the assumption is about 127·2·L·M/m for a value it did not see.
//
// [reorderSwapWins] asks each of its rules with the bound that fits what the rule protects.
//
// # What changed since
//
// A write to the property and a node that came or went since may have added to the value or taken from it: both ends are
// moved by the number of those that are counted, as those of a histogram ([statsRangeEstimateInner]). Two kinds are
// not counted, and the interval does not allow for them:
//
//   - a SET between the snapshot of the refresh and the publication of its statistics;
//   - nodes that gained the label and as many that lost it, since only the difference of the two counts is known.
//
// # Ranges
//
// The nodes in a range are counted in the same way, with g = 127: values that are near each other often lie together, and
// fullest speaks of equal values only. The number c of them in the sample is not known but for an interval. The
// histogram gives their share with an error of 1/B. It was built from counts that were multiplied by the factor f and
// rounded, each at least 1 before, so that a sum x of its counts stands for x/(f + 1/2) to x/(f - 1/2) nodes of the
// sample when f > 1, and for x when f = 1. The ends of that interval go into the two bounds.
//
// # Sources
//
//   - W. Hoeffding, Probability inequalities for sums of bounded random variables, JASA 58 (1963), theorem 4.
//   - A. Maurer, A bound on the deviation probability for sums of non-negative random variables, JIPAM 4(1) (2003),
//     article 15, theorem 1.
//   - S. Boucheron, G. Lugosi, P. Massart, Concentration Inequalities (2013), corollary 2.11 (Bernstein).

import (
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// statsBoundRisk is a, the probability that one end of the interval does not hold.
const statsBoundRisk = 1.0 / 40

// sampledColumn is what the interval needs of the sample behind one bundle of statistics and the bundle does not
// hold. A refresh that read every page has one too, for skipped. It is immutable.
//
// It is in memory only, like the statistics of relationships (rel_stats.go): the format of a persisted bundle has no
// place for it (docs/storage-format-v1.md §12.8). After an open there is no interval until the next refresh.
type sampledColumn struct {
	pages, total uint64  // m and M
	factor       float64 // the counts of the bundle are those of the sample times this
	fullest      int64   // the most nodes with one value on one page of the sample
	outside      int64   // no value that is not in the MCV list has more nodes in the sample
	skipped      int64   // the nodes of the sample whose value was not read, because it is long ([statsInlineValue])
}

// sampledColumns has the sample of each bundle of one refresh. The key is the bundle itself, so a bundle of
// another refresh has none.
type sampledColumns map[*stats.Stats[expr.Value]]sampledColumn

// sampledStats is the optional capability of a [statsSource] that knows the samples of its bundles.
type sampledStats interface {
	sampledColumn(st *stats.Stats[expr.Value]) (sampledColumn, bool)
}

// sampledColumn implements [sampledStats].
func (s *lpgLabelResolver) sampledColumn(st *stats.Stats[expr.Value]) (sampledColumn, bool) {
	if s.eng == nil {
		return sampledColumn{}, false
	}
	all := s.eng.statsSamples.Load()
	if all == nil {
		return sampledColumn{}, false
	}
	c, ok := (*all)[st]
	return c, ok
}

// sampleBound returns the interval of the number of nodes of the store with a value of which the sample has c, when no
// page has more than fullest of them.
func (s *sampledColumn) sampleBound(c, fullest float64) (low, high float64) {
	gl := fullest * math.Log(1/statsBoundRisk)
	d := gl + math.Sqrt(gl*(gl+2*c))
	scale := float64(s.total) / float64(s.pages)
	return max(c-d, 0) * scale, (c + d) * scale
}

// rangeBound returns the interval of the number of nodes of the store in a range whose share of a histogram of depth
// depth is share, known but for err.
func (s *sampledColumn) rangeBound(share, err, depth float64) (low, high float64) {
	round := 0.0
	if s.factor > 1 {
		round = 0.5
	}
	least := max(share-err, 0) * depth / (s.factor + round)
	most := min(share+err, 1)*depth/(s.factor-round) + float64(s.skipped)
	low, _ = s.sampleBound(least, record.NodeSlotsPerPage)
	_, high = s.sampleBound(most, record.NodeSlotsPerPage)
	return low, high
}

// sampledRows is the interval of a number of rows that a sample gives.
type sampledRows struct {
	low, high       float64 // with sampledColumn.fullest
	lowest, highest float64 // without an assumption
}

// sampleOf returns the sample behind st, when src knows it.
func sampleOf(src statsSource, st *stats.Stats[expr.Value]) (sampledColumn, bool) {
	if known, ok := src.(sampledStats); ok {
		return known.sampledColumn(st)
	}
	return sampledColumn{}, false
}

// unreadTexts returns how many nodes of the label of st can have a text that the refresh did not read, when it read every
// page. A bundle that came from the store does not say so. Then it is every node that no histogram holds, be it that its
// text is long, that it has no value or one of another kind.
func unreadTexts(src statsSource, st *stats.Stats[expr.Value]) int64 {
	if col, ok := sampleOf(src, st); ok {
		return col.skipped
	}
	unread := st.LabelCount()
	for _, dom := range [...]stats.Domain{statsDomainNumeric, statsDomainString} {
		if h, ok := st.Histogram(dom); ok {
			unread -= h.Total()
		}
	}
	return max(unread, 0)
}

// statsSampledEquality returns the interval of the number of nodes with label whose prop equals literal, from the
// statistics of a sample. ok is false when they come from no sample, are not fresh or do not cover the literal.
func statsSampledEquality(src statsSource, label, prop string, literal expr.Value, pop labelPopulation) (r sampledRows, ok bool) {
	st, ok := lookupStats(src, label, prop)
	if !ok || !st.Sampled() || !pop.known || !statsInlineValue(literal) || isNaNValue(literal) {
		return r, false
	}
	col, ok := sampleOf(src, st)
	pop.durable = durableStats(src)
	if !ok || !statsSnapshotFresh(st, pop) {
		return r, false
	}
	c, seen := float64(col.outside), false
	if n, hit := st.MCV.Lookup(expr.EquivalentHash(literal), literal, statsEquivalent); hit {
		c, seen = math.Round(float64(n)/col.factor), true
	}
	r.low, r.high = col.sampleBound(c, float64(max(col.fullest, 1)))
	r.lowest, r.highest = col.sampleBound(c, record.NodeSlotsPerPage)
	if !seen {
		r.low, r.lowest = 0, 0 // the sample may have none of them
	}
	drift := float64(st.Delta()) + float64(st.PopulationDrift(int64(pop.n)))
	r.low, r.lowest = max(r.low-drift, 0), max(r.lowest-drift, 0)
	r.high, r.highest = min(r.high+drift, pop.n), min(r.highest+drift, pop.n)
	return r, true
}

// statsInlineValue reports whether a node with the value v holds v itself and not a reference to it. A refresh does not
// read the others, so it says nothing of them.
func statsInlineValue(v expr.Value) bool {
	switch x := v.(type) {
	case expr.IntegerValue, expr.FloatValue, expr.BoolValue:
		return true
	case expr.StringValue:
		return len(x) <= pagefile.BigValueBytes/2 // the stored form is a few bytes longer
	}
	return false
}
