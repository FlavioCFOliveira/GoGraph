package cypher

// paged_estimate.go — the planner's estimate of D(label, type, direction), the relationships
// of a type at the nodes with a label.
//
// The store has exact counters of the relationships of a type and of the nodes with a label,
// and none of the two together (docs/storage-format-v1.md §12.7). So the answer is exact only
// where one of the two counters is zero. Otherwise it comes from the statistics of the engine's
// last refresh (rel_stats.go) while they are fresh, and else from a small sample that the engine takes
// when a plan needs it (rel_sample.go).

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

// engineSource is the optional capability of an estimate source that belongs to an engine: the
// engine, which holds the statistics of relationships, or nil.
type engineSource interface {
	engine() *Engine
}

// engine implements [engineSource].
func (s *lpgLabelResolver) engine() *Engine { return s.eng }

// relEstimate is an estimate of a number of relationships. low and high are the ends of the
// interval that holds the number, some 95 times in 100 when it comes from a sample. A decision for
// another plan than the written one takes the end that speaks against it.
type relEstimate struct {
	estimate
	low, high float64
}

// pagedRelCountEstimate estimates the relationships of type relType that leave (count.Out) or
// reach (count.In) the nodes with label, at ps's snapshot. For no label that is the exact number of
// all relationships of the type. It is an exact zero when the
// store has no such node or relationship, or never tokenised a name. Otherwise it is estStats
// from the last refresh of e, or estSample from a sample of the type, which it may take first
// ([relSampler.ends]). It is estFallback, which keeps the planner on its default plan, when neither
// knows, when e is nil and when a counter declines (D24). So it is after a read failure and a
// cancellation, which end the statement ([planReadFailed]).
func pagedRelCountEstimate(ctx context.Context, ps exec.PagedSource, e *Engine, label, relType string, dir count.Direction) relEstimate {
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
	if label != "" {
		if k.label, ok, err = ps.PagedTokens().Lookup(ctx, record.TokenLabel, label); err != nil {
			return failed(err)
		} else if !ok {
			return none
		}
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
	if label == "" {
		if !exactRels {
			cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
			return fallback
		}
		n := float64(rels)
		return relEstimate{estimate: estimate{rows: n, source: estExact}, low: n, high: n}
	}
	nodes, exactNodes, err := cc.Nodes(ctx, k.label)
	if err != nil {
		return failed(err)
	}
	if exactNodes && nodes == 0 {
		return none
	}
	if e != nil && exactRels && exactNodes {
		if st := e.relStats.Load(); st != nil {
			if est, ok := st.ends(k, nodes, rels); ok {
				return est
			}
		}
		// A statement that has failed already takes no sample.
		v, isErr := ps.(pagedViewErr)
		if pg := pagedGraphOf(e.g); pg != nil && (!isErr || v.Err() == nil) {
			est, ok, err := e.relSamples.ends(ctx, pg, k, nodes, rels)
			if err != nil {
				return failed(err)
			}
			if ok {
				return est
			}
		}
	}
	cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
	return fallback
}
