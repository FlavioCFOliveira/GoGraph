package cypher

// paged_estimate.go — the planner's estimate of D(label, type, direction), the relationships
// of a type at the nodes with a label.
//
// The store has exact counters of the relationships of a type and of the nodes with a label,
// and none of the two together (docs/storage-format-v1.md §12.7). So the answer is exact only
// where one of the two counters is zero. Otherwise it comes from the statistics of the engine's
// last refresh (rel_stats.go), and an engine without them has no estimate.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedSeamSource is the optional capability of an estimate source that reads a
// paged view: the view's read seam, or nil on the in-memory engine.
type pagedSeamSource interface {
	pagedSeam() exec.PagedSource
}

// pagedSeam implements [pagedSeamSource].
func (s *lpgLabelResolver) pagedSeam() exec.PagedSource { return pagedOf(s.g) }

// pagedSeamOf returns the paged seam of an estimate source, or nil.
func pagedSeamOf(src any) exec.PagedSource {
	if p, ok := src.(pagedSeamSource); ok {
		return p.pagedSeam()
	}
	return nil
}

// relStatisticsSource is the optional capability of an estimate source that belongs to an
// engine: the relationship statistics of its last refresh, or nil.
type relStatisticsSource interface {
	relStatistics() *relStatistics
}

// relStatistics implements [relStatisticsSource].
func (s *lpgLabelResolver) relStatistics() *relStatistics {
	if s.eng == nil {
		return nil
	}
	return s.eng.relStats.Load()
}

// relEstimate is an estimate of a number of relationships and its error, which is 0 for one
// that is exact.
type relEstimate struct {
	estimate
	absErr float64
}

// low and high are the ends of the interval that holds the number. A decision for another
// plan than the written one takes the end that speaks against it.
func (e relEstimate) low() float64  { return max(e.rows-e.absErr, 0) }
func (e relEstimate) high() float64 { return e.rows + e.absErr }

// pagedRelCountEstimate estimates the relationships of type relType that leave (count.Out) or
// reach (count.In) the nodes with label, at ps's snapshot. It is an exact zero when the
// store has no such node or relationship, or never tokenised a name. Otherwise it is estStats
// from st, and estFallback, which keeps the planner on its default plan, when st is nil or
// does not know, and when a counter declines (D24). So it is after a read failure, which ends
// the statement ([planReadFailed]).
func pagedRelCountEstimate(ctx context.Context, ps exec.PagedSource, st *relStatistics, label, relType string, dir count.Direction) relEstimate {
	cmetrics.IncCounter(countMetricLookup, 1) // observability (#2087)
	none := relEstimate{estimate: estimate{source: estExact}}
	fallback := relEstimate{estimate: estimate{source: estFallback}}
	failed := func(err error) relEstimate {
		planReadFailed(ps, err)
		return fallback
	}
	k := relEndKey{dir: dir}
	var ok bool
	var err error
	if k.label, ok, err = ps.PagedTokens().Lookup(ctx, record.TokenLabel, label); err != nil {
		return failed(err)
	} else if !ok {
		return none
	}
	if k.relType, ok, err = ps.PagedTokens().Lookup(ctx, record.TokenRelType, relType); err != nil {
		return failed(err)
	} else if !ok {
		return none
	}
	cc := ps.PagedKernel().Counts(ps.PagedSnapshot(), ps.PagedCountDeltas())
	rels, exactRels, err := cc.Relationships(ctx, k.relType)
	if err != nil {
		return failed(err)
	}
	if exactRels && rels == 0 {
		return none
	}
	nodes, exactNodes, err := cc.Nodes(ctx, k.label)
	if err != nil {
		return failed(err)
	}
	if exactNodes && nodes == 0 {
		return none
	}
	if st != nil && exactRels && exactNodes {
		if rows, absErr, ok := st.ends(k, nodes, rels); ok {
			return relEstimate{estimate: estimate{rows: rows, source: estStats}, absErr: absErr}
		}
	}
	cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
	return fallback
}
