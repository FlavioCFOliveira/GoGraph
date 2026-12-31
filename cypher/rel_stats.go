package cypher

// rel_stats.go — the statistics of relationships by the label of an end (rmp #4247).
//
// The planner wants D(label, type, direction): the relationships of a type that start, or
// end, at the nodes with a label. The store keeps no counter of it, because a label change
// would have to read every relationship of its node. [Engine.RefreshStatistics] estimates it
// from the store with the statistics of the properties: it reads the ends of a bounded sample
// of relationships and counts their labels. The share of a type's sampled relationships that
// have the label, times the exact number of relationships of the type at the snapshot of the
// statement, is the estimate.
//
// These statistics are in memory, for each engine. They are not a part of the persisted set
// (docs/storage-format-v1.md §12.8), so an engine that has not refreshed has none, and its
// planner keeps the plan as it is written.

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	// relStatsMaxPages bounds the pages of relationship records one refresh reads, chosen
	// and read as those of the nodes are ([buildPagedStats]).
	relStatsMaxPages = pagedStatsDefaultMaxPages
	// relStatsFullPages is the number of pages of which every relationship is taken. Of more
	// pages one relationship in several is, so that a refresh reads the labels of at most the
	// ends of about relStatsFullPages × record.RelSlotsPerPage (32 640) relationships, which
	// are pages of nodes in no order.
	relStatsFullPages = 128
	// relStatsMinSample is the smallest number of relationships of a type in a sample for
	// which the type has an estimate. With it the error is a tenth of the type's
	// relationships ([relStatistics.ends]).
	relStatsMinSample = 100
	// relStatsMaxCells bounds the counts, and the labels, that one set of statistics holds.
	relStatsMaxCells = 1 << 16
)

// relEndKey is one end of the relationships of a type: at a node with the label.
type relEndKey struct {
	label, relType uint32
	dir            count.Direction
}

// relTypeSample is what a refresh found of one type.
type relTypeSample struct {
	sampled int64 // relationships in the sample
	total   int64 // relationships at the snapshot of the refresh
}

// relStatistics are the statistics of one refresh. They are immutable once published, and safe
// for concurrent use then.
type relStatistics struct {
	cells  map[relEndKey]int64 // relationships of the sample; one that is absent is 0
	types  map[uint32]relTypeSample
	labels map[uint32]int64 // nodes with the label at the snapshot of the refresh
	// complete reports that the sample is every relationship, so the counts are exact at the
	// snapshot of the refresh.
	complete bool
	// capped reports that a bound left counts out: an absent one is not known.
	capped bool
}

// buildRelStatistics samples the relationships of pg visible at s. It spawns no goroutine and
// honours ctx.
func buildRelStatistics(ctx context.Context, pg *paged.Graph[string, float64], s mvcc.Snapshot, maxPages int) (*relStatistics, error) {
	k := pg.Kernel()
	hw := pg.Components().RelIDs.HighWater()
	total := (hw + record.RelSlotsPerPage - 1) / record.RelSlotsPerPage
	want := min(uint64(maxPages), total) //nolint:gosec // G115: a positive bound
	every := (want + relStatsFullPages - 1) / relStatsFullPages
	st := &relStatistics{
		cells: map[relEndKey]int64{}, types: map[uint32]relTypeSample{}, labels: map[uint32]int64{},
		complete: want == total && every <= 1,
	}
	sets := newLabelSets(ctx, k, s)
	defer sets.close()
	rc := k.RelCursor()
	defer rc.Close()
	type setEnd struct {
		set, relType uint32
		dir          count.Direction
	}
	bySet := map[setEnd]int64{}
	// Algorithm S, as for the pages of the nodes; seeded from the snapshot, so a refresh is
	// reproducible.
	rng := rand.New(rand.NewPCG(s.StartTS, ^hw)) //nolint:gosec // G404: sampling, not security
	var chosen, seen uint64
	for p := uint64(0); p < total && chosen < want; p++ {
		if want < total && rng.Uint64N(total-p) >= want-chosen {
			continue
		}
		chosen++
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		from := p * record.RelSlotsPerPage
		rc.Scan(ctx, s, from, from+record.RelSlotsPerPage)
		for rc.Next() {
			if seen++; seen%every != 0 {
				continue
			}
			src, err := sets.of(ctx, rc.Source())
			if err != nil {
				return nil, err
			}
			dst, err := sets.of(ctx, rc.Target())
			if err != nil {
				return nil, err
			}
			t := rc.Type()
			sample := st.types[t]
			sample.sampled++
			st.types[t] = sample
			bySet[setEnd{src, t, count.Out}]++
			bySet[setEnd{dst, t, count.In}]++
		}
		if err := rc.Err(); err != nil {
			return nil, fmt.Errorf("cypher: statistics sample, relationship page %d: %w", p, err)
		}
	}
	for e, n := range bySet {
		for _, l := range sets.sets[e.set] {
			key := relEndKey{label: l, relType: e.relType, dir: e.dir}
			if _, ok := st.cells[key]; !ok && len(st.cells) >= relStatsMaxCells {
				st.capped = true
				continue
			}
			st.cells[key] += n
		}
	}
	cc := k.Counts(s, nil)
	for t, sample := range st.types {
		n, exact, err := cc.Relationships(ctx, t)
		if err != nil {
			return nil, fmt.Errorf("cypher: statistics, count of relationship type %d: %w", t, err)
		}
		if !exact { // trimmed above s (D24): what the sample says
			n = scaleCount(sample.sampled*int64(every), float64(total)/float64(chosen)) //nolint:gosec // G115: at most relStatsMaxPages
		}
		sample.total = n
		st.types[t] = sample
	}
	for tok, err := range pg.Tokens().All(ctx, record.TokenLabel) {
		if err != nil {
			return nil, fmt.Errorf("cypher: read label tokens: %w", err)
		}
		if len(st.labels) >= relStatsMaxCells {
			break // a label without a count has no estimate
		}
		n, exact, err := cc.Nodes(ctx, tok.ID)
		if err != nil {
			return nil, fmt.Errorf("cypher: statistics, count of label %d: %w", tok.ID, err)
		}
		if exact && n > 0 {
			st.labels[tok.ID] = n
		}
	}
	return st, nil
}

// ends estimates the relationships of k's type and direction at the nodes with k's label,
// where nodes and rels are the exact numbers of those nodes and of the relationships of the
// type at the snapshot of the statement. absErr is the error of rows, in relationships: what
// the number of relationships changed by since the refresh and, for a sample of n, a share of
// 1/√n of the relationships of the type, which is at least twice the standard error of a
// proportion. ok is false when the statistics do not know, or when either number drifted as
// far from that of the refresh as makes a statistic of a property stale
// ([statsSnapshotFresh]).
func (st *relStatistics) ends(k relEndKey, nodes, rels int64) (rows, absErr float64, ok bool) {
	t, seen := st.types[k.relType]
	if !seen || !relCountFresh(rels, t.total) || !relCountFresh(nodes, st.labels[k.label]) {
		return 0, 0, false
	}
	if !st.complete && t.sampled < relStatsMinSample {
		return 0, 0, false
	}
	n, counted := st.cells[k]
	if !counted && st.capped {
		return 0, 0, false
	}
	rows = float64(rels) * (float64(n) / float64(t.sampled))
	absErr = math.Abs(float64(rels) - float64(t.total))
	if !st.complete {
		absErr += float64(rels) / math.Sqrt(float64(t.sampled))
	}
	return rows, absErr, true
}

// relCountFresh reports whether a count that was then at the refresh and is now at the
// statement drifted less than the bound of [statsSnapshotFresh].
func relCountFresh(now, then int64) bool {
	if now <= 0 || then <= 0 {
		return false
	}
	return math.Abs(float64(now)-float64(then))/float64(min(now, then)) < statsRangeBreakEven-1.0/float64(statsHistogramBuckets)
}
