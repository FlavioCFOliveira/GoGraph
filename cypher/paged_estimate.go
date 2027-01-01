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

// relTypeCount is the exact number of relationships of one type that a statement sees, from which
// it estimates how many of them are at the nodes with a label. A decision compares two such estimates of
// one type, so the type is counted once for both. It is a plain value, owned by one planning.
type relTypeCount struct {
	ctx     context.Context //nolint:containedctx // of one planning
	ps      exec.PagedSource
	e       *Engine // nil for none
	relType uint32
	rels    int64
	// none reports that the store has no such relationship, and known that rels is their number.
	none, known bool
}

// countRelType counts the relationships of relType at the snapshot of src. When src reads no paged
// store, the counter declines (D24) or a read fails, which ends the statement ([planReadFailed]), the number
// is not known.
func countRelType(src any, relType string) relTypeCount {
	t := relTypeCount{ctx: resolverContext(src), ps: pagedSeamOf(src)}
	if t.ps == nil {
		return t
	}
	if s, ok := src.(engineSource); ok {
		t.e = s.engine()
	}
	tok, ok, err := t.ps.PagedTokens().Lookup(t.ctx, record.TokenRelType, relType)
	if err == nil && ok {
		t.relType = tok
		t.rels, t.known, err = t.ps.PagedKernel().Counts(t.ps.PagedSnapshot(), t.ps.PagedCountDeltas()).Relationships(t.ctx, tok)
	}
	if err != nil {
		planReadFailed(t.ps, err)
		t.known = false
		return t
	}
	t.none = !ok || t.known && t.rels == 0
	return t
}

// relEnd is one end of the relationships of a type: at the nodes with label, "" for all nodes.
type relEnd struct {
	label string
	dir   count.Direction // count.Out: the relationships that leave the nodes, count.In: those that reach them
	nodes *estimate       // of the number of nodes with the label; nil, or not exact, when nobody has read it
}

// roughly accepts any sample.
func roughly(*relSample) bool { return true }

// at estimates the number of the relationships of the type at e. For no label that is the exact number of
// all of them.
//
// The estimate is an exact zero when the store has no such node or relationship, or never tokenised a name.
// Otherwise it is estStats from the last refresh of the engine, or estSample from a sample of the type
// that enough accepts, which it may take first ([relSampler.take]). It is estFallback, which keeps the planner on
// its default plan, when neither knows, when there is no engine and when a counter declines (D24). So it is
// after a read failure and a cancellation, which end the statement ([planReadFailed]).
func (t *relTypeCount) at(e relEnd, enough func(*relSample) bool) relEstimate {
	est, k, nodes := t.settled(e)
	if k == nil {
		return est
	}
	if x := t.sample([]labelNodes{{k.label, nodes}}, enough); x != nil {
		if est, ok := x.estimate(*k, t.rels); ok {
			return est
		}
	}
	cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
	return est
}

// decide reports whether another plan than the written one is cheaper by wins, for the numbers of
// relationships of the type at the ends a and b: wins(a, b) stays true where a is larger or b smaller. A number
// that is not known keeps the written plan.
//
// It takes a sample only when the exact counts leave the question open, and no larger one than answers it.
// The answer is yes when wins says so for all numbers that the intervals of the sample allow, and no
// as soon as it says so for none, or when the full sample allows both.
func (t *relTypeCount) decide(a, b relEnd, wins func(a, b float64) bool) bool {
	estA, ka, nodesA := t.settled(a)
	estB, kb, nodesB := t.settled(b)
	if ka == nil && planStaysDefault(estA.estimate) || kb == nil && planStaysDefault(estB.estimate) {
		return false
	}
	all := float64(t.rels)
	var at []labelNodes
	if ka != nil {
		at = append(at, labelNodes{ka.label, nodesA})
		estA.low, estA.high = 0, all // nothing is known of it yet
	}
	if kb != nil {
		at = append(at, labelNodes{kb.label, nodesB})
		estB.low, estB.high = 0, all
	}
	switch always, never := judge(estA, estB, all, all, wins); {
	case always || never:
		return always
	case at == nil:
		return false
	}
	verdict := func(x *relSample) (always, never, ok bool) {
		estA, estB, onlyA, onlyB := estA, estB, all, all
		okA, okB := true, true
		if ka != nil {
			estA, okA = x.estimate(*ka, t.rels)
		}
		if kb != nil {
			estB, okB = x.estimate(*kb, t.rels)
		}
		if !okA || !okB {
			return false, false, false
		}
		if ka != nil && kb != nil {
			a, b := x.apart(*ka, *kb, t.rels)
			onlyA, onlyB = a.high, b.high
		}
		always, never = judge(estA, estB, onlyA, onlyB, wins)
		return always, never, true
	}
	x := t.sample(at, func(x *relSample) bool {
		always, never, ok := verdict(x)
		return ok && (always || never)
	})
	if x != nil {
		if always, _, ok := verdict(x); ok {
			return always
		}
	}
	cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
	return false
}

// judge reports whether wins holds for all, or for none, of the pairs of numbers in the intervals of a and b of which the
// first is larger by at most onlyA and the second by at most onlyB. Those are the most relationships that
// are at one end and not at the other: where every relationship of a type is at both, the two numbers
// are one, however wide its interval is. The costs that wins compares are linear in the numbers, so the
// corners of the region tell for all of it.
func judge(a, b relEstimate, onlyA, onlyB float64, wins func(a, b float64) bool) (always, never bool) {
	always = wins(a.low, min(b.high, a.low+onlyB)) && wins(max(a.low, b.high-onlyB), b.high)
	never = !wins(a.high, max(b.low, a.high-onlyA)) && !wins(min(a.high, b.low+onlyA), b.low)
	return always, never
}

// sample returns a sample of the type ([relSampler.take]), or nil.
func (t *relTypeCount) sample(at []labelNodes, enough func(*relSample) bool) *relSample {
	// A statement that has failed already takes no sample.
	v, isErr := t.ps.(pagedViewErr)
	pg := pagedGraphOf(t.e.g)
	if pg == nil || isErr && v.Err() != nil {
		return nil
	}
	x, err := t.e.relSamples.take(t.ctx, pg, t.relType, t.rels, at, enough)
	if err != nil {
		planReadFailed(t.ps, err)
		return nil
	}
	return x
}

// settled estimates e without a sample. When only a sample can tell, it returns what the sample is asked
// for, k and the number of nodes with its label; k is nil otherwise.
func (t *relTypeCount) settled(e relEnd) (est relEstimate, k *relEndKey, nodes int64) {
	none := relEstimate{estimate: estimate{source: estExact}}
	fallback := relEstimate{estimate: estimate{source: estFallback}}
	if t.ps == nil {
		return fallback, nil, 0
	}
	cmetrics.IncCounter(countMetricLookup, 1) // observability (#2087)
	if t.none {
		return none, nil, 0
	}
	if e.label == "" {
		if !t.known {
			cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
			return fallback, nil, 0
		}
		n := float64(t.rels)
		return relEstimate{estimate: estimate{rows: n, source: estExact}, low: n, high: n}, nil, 0
	}
	label, ok, err := t.ps.PagedTokens().Lookup(t.ctx, record.TokenLabel, e.label)
	if err == nil && !ok {
		return none, nil, 0
	}
	var n int64
	exact := e.nodes != nil && e.nodes.source == estExact
	if exact {
		n = int64(e.nodes.rows)
	} else if err == nil {
		n, exact, err = t.ps.PagedKernel().Counts(t.ps.PagedSnapshot(), t.ps.PagedCountDeltas()).Nodes(t.ctx, label)
	}
	if err != nil {
		planReadFailed(t.ps, err)
		return fallback, nil, 0
	}
	if exact && n == 0 {
		return none, nil, 0
	}
	if t.e == nil || !t.known || !exact {
		cmetrics.IncCounter(countMetricLookupVeto, 1) // observability (#2087)
		return fallback, nil, 0
	}
	key := relEndKey{label: label, relType: t.relType, dir: e.dir}
	if st := t.e.relStats.Load(); st != nil {
		if est, ok := st.ends(key, n, t.rels); ok {
			return est, nil, 0
		}
	}
	return fallback, &key, n
}
