package cypher

// paged_estimate.go — the relationship count estimates on the paged engine
// (D575).
//
// The count-estimate providers (count_estimate.go) read the in-memory engine's
// relationship count store, keyed by the in-memory label registry. A
// store-backed engine maintains neither: its relationship counters E, D and T
// live in the paged store's durable count store, keyed by the store's label and
// relationship-type tokens, and are read at a snapshot through the kernel's
// count cursor. Read through the in-memory store, every relationship estimate
// on a paged graph was a fabricated exact zero. The providers therefore read the
// paged counters whenever their resolver reads a paged view.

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

// pagedRelCountEstimate returns the paged relationship counter
// (:start)-[:relType]->(:end) at ps's snapshot: E(relType) with both labels
// empty, the degree sum of the one named endpoint, or T(start, relType, end). A
// label or type the store never tokenised has no relationship, so the count is
// an exact zero. A counter that declines (D24) yields estFallback, which keeps
// the planner on its default plan. So does a read failure, which ends the
// statement ([planReadFailed]).
func pagedRelCountEstimate(ctx context.Context, ps exec.PagedSource, start, relType, end string) estimate {
	cmetrics.IncCounter(countMetricLookup, 1) // observability (#2087)
	ts := ps.PagedTokens()
	resolve := func(kind record.TokenKind, name string) (tok uint32, exists bool, err error) {
		if name == "" {
			return count.AnyLabel, true, nil
		}
		return ts.Lookup(ctx, kind, name)
	}
	s, okS, err := resolve(record.TokenLabel, start)
	if err != nil {
		planReadFailed(ps, err)
		return estimate{source: estFallback}
	}
	e, okE, err := resolve(record.TokenLabel, end)
	if err != nil {
		planReadFailed(ps, err)
		return estimate{source: estFallback}
	}
	t, okT, err := ts.Lookup(ctx, record.TokenRelType, relType)
	if err != nil {
		planReadFailed(ps, err)
		return estimate{source: estFallback}
	}
	if !okS || !okE || !okT {
		return estimate{rows: 0, source: estExact}
	}
	n, exact, err := ps.PagedKernel().Counts(ps.PagedSnapshot(), ps.PagedCountDeltas()).Relationships(ctx, s, t, e)
	if err != nil {
		planReadFailed(ps, err)
	}
	if err != nil || !exact {
		cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
		return estimate{source: estFallback}
	}
	return estimate{rows: float64(n), source: estExact}
}
