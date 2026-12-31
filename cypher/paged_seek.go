package cypher

// paged_seek.go — the index-driven access paths on the paged engine (sprint 382
// task 3455, catalogue need N72).
//
// The plans that rewrite a Selection over a scan into an index access path keep
// their recognisers and their cost gates. Where they construct the operator,
// the paged engine hands the operator an [exec.PagedPropIndex] instead of the old
// engine's in-memory index, and builds it without the DescribesSnapshot proof
// (rmp #2937) and without a label-scan fallback or label bitmap: every candidate
// the paged index returns is rechecked against the version the reader's
// snapshot sees — it exists, carries the index's label or type and holds a
// matching value (D9a) — so the seek's answer is the snapshot's answer. Hash and
// range index kinds are one ordered tree (D10a).

import (
	"context"
	"errors"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	sindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// leafExtraLabels returns the labels of leaf other than label — the labels a
// candidate of a seek on label must also carry — or nil for a single-label
// leaf.
func leafExtraLabels(leaf leafLabels, label string) []string {
	if !leaf.multi() {
		return nil
	}
	out := make([]string, 0, len(leaf.extra)+1)
	if leaf.scan != label {
		out = append(out, leaf.scan)
	}
	for _, l := range leaf.extra {
		if l != label {
			out = append(out, l)
		}
	}
	return out
}

// newPagedHashSeek builds the paged equality seek of guard's (label, key) for
// seekVal. It keeps the old seek's kind gate — the catalogued index sub decides
// which seek values the plan may serve — so the plan shapes are the old ones.
func newPagedHashSeek(sub index.Subscriber, seekVal expr.Value, guard *hashSeekGuard) (*exec.NodeByIndexSeek, bool) {
	switch sub.(type) {
	case hashStringLookup:
		if seekVal.Kind() != expr.KindString {
			return nil, false
		}
	case hashInt64Lookup:
		if seekVal.Kind() != expr.KindInteger {
			return nil, false
		}
	default:
		return nil, false
	}
	leaf := new(pagedSeekLeaf)
	leaf.idx = *exec.NewPagedNodeIndex(guard.snap.paged, guard.label, guard.key, leafExtraLabels(guard.leaf, guard.label))
	leaf.op = *exec.NewNodeByIndexSeek(&leaf.idx, seekVal)
	return &leaf.op, true
}

// pagedSeekLeaf holds an equality seek and the lookup it reads through in one
// allocation (rmp #3534): the operator is the lookup's only user.
type pagedSeekLeaf struct {
	idx exec.PagedPropIndex
	op  exec.NodeByIndexSeek
}

// newPagedSeekSet builds the paged key-set seek on (label, prop); leaf names every label a
// candidate must carry. The operator gets no budget: the planner has counted the entries
// ([pagedPostingCountWithinBudget]), and a statement that writes nodes before the seek starts
// would end with [exec.ErrSeekSetOverBudget] instead of its rows.
func newPagedSeekSet(ps exec.PagedSource, label, prop string, leaf leafLabels, keys []expr.Value) *exec.NodeByIndexSeekSet {
	return exec.NewNodeByIndexSeekSet(exec.NewPagedNodeIndex(ps, label, prop, leafExtraLabels(leaf, label)), keys, 0)
}

// pagedRangeScan builds the paged range scan of the node index on
// (label, prop) over the inclusive [lo, hi] superset; the caller keeps the
// residual Selection that enforces the exact predicate. No label restriction
// is applied: the index's own recheck guarantees the label.
func pagedRangeScan(ps exec.PagedSource, label, prop string, lo, hi exec.RangeBound) *exec.NodeByIndexRangeScan {
	return exec.NewNodeByIndexRangeScan(exec.NewPagedNodeIndex(ps, label, prop, nil), lo, hi)
}

// pagedNumericBound returns the exact index bound of a numeric range end, the
// operand as written (an integer stays an integer: its float64 image is lossy
// above 2^53): nil (unbounded) for an absent or infinite end, exclusive for a
// strict comparison.
func pagedNumericBound(b *numericBound) *sindex.Bound {
	if b == nil || math.IsInf(b.value, 0) {
		return nil
	}
	return &sindex.Bound{Value: b.prop(), Exclusive: !b.include}
}

// pagedStringRangeBound returns the exact index bound of a string range end:
// nil (unbounded) for an absent end, exclusive for a strict comparison.
func pagedStringRangeBound(b *exec.RangeBound) (*sindex.Bound, bool) {
	if b == nil {
		return nil, true
	}
	sv, ok := b.Value.(expr.StringValue)
	if !ok {
		return nil, false
	}
	return &sindex.Bound{Value: lpg.StringValue(string(sv)), Exclusive: !b.Include}, true
}

// pagedRelTypeFetch is the paged relationship LOOKUP scan of relType.
func pagedRelTypeFetch(ps exec.PagedSource, relType string) func(context.Context) ([]exec.RelIndexHit, error) {
	return func(ctx context.Context) ([]exec.RelIndexHit, error) {
		return exec.PagedRelTypeHits(ctx, ps, relType)
	}
}

// pagedRelEqFetch is the paged equality seek of the relationship index on
// (relType, prop).
func pagedRelEqFetch(ps exec.PagedSource, relType, prop string, v lpg.PropertyValue) func(context.Context) ([]exec.RelIndexHit, error) {
	idx := exec.NewPagedRelIndex(ps, relType, prop)
	return func(ctx context.Context) ([]exec.RelIndexHit, error) {
		return idx.RelHitsEqual(ctx, v)
	}
}

// pagedRelRangeFetch is the paged range seek of the relationship index on
// (relType, prop), with exact ends.
func pagedRelRangeFetch(ps exec.PagedSource, relType, prop string, lo, hi *sindex.Bound) func(context.Context) ([]exec.RelIndexHit, error) {
	idx := exec.NewPagedRelIndex(ps, relType, prop)
	return func(ctx context.Context) ([]exec.RelIndexHit, error) {
		return idx.RelHitsRange(ctx, lo, hi)
	}
}

// pagedRelAdmit is the leaf-label check of a relationship index access path on
// the paged engine: whether node a carries label at the reader's snapshot. A
// read failure is recorded on the view and rejects the node.
func pagedRelAdmit(ps exec.PagedSource, label string) func(graph.NodeID) bool {
	return func(a graph.NodeID) bool {
		r := pagedReader(ps)
		ok, err := r.nodeHasLabel(uint64(a), label)
		if err != nil {
			_ = r.fail(err) // recorded on the view, which fails the statement
			return false
		}
		return ok
	}
}

// pagedRelRangeSelective applies the node range seek's gate to a relationship
// index: the in-range count must lie within [rangeSeekMaxSelectivity] of the
// type's population, which is the durable relationship counter E(type) (NOTE
// 4706) and at least [rangeSeekMinLabelPopulation]. The in-range count is the
// index's budgeted CountRange. A declined counter declines the seek, which keeps the scan
// — a cost decision, never a correctness one. A read failure ends the statement
// ([planReadFailed]).
func pagedRelRangeSelective(ctx context.Context, ps exec.PagedSource, relType, prop string, lo, hi *sindex.Bound) bool {
	tok, ok, err := ps.PagedTokens().Lookup(ctx, record.TokenRelType, relType)
	if err != nil {
		planReadFailed(ps, err)
		return false
	}
	if !ok {
		return false
	}
	n, exact, err := ps.PagedKernel().Counts(ps.PagedSnapshot(), ps.PagedCountDeltas()).Relationships(ctx, count.AnyLabel, tok, count.AnyLabel)
	if err != nil {
		planReadFailed(ps, err)
		return false
	}
	if !exact || n < int64(rangeSeekMinLabelPopulation) {
		return false
	}
	budget := uint64(float64(n) * rangeSeekMaxSelectivity)
	_, within, err := exec.NewPagedRelIndex(ps, relType, prop).CountRange(ctx, lo, hi, budget)
	if err != nil {
		planReadFailed(ps, err)
		return false
	}
	return within
}

// pagedMergeProber is the [exec.MergeIndexProber] of the paged engine (task
// 3455): the MERGE match phase seeks the paged property index covering a
// pattern's (label, key) and rechecks every candidate against the
// transaction's current snapshot, which sees its own earlier writes (D9a).
//
// It holds only the seam and is safe for concurrent use.
type pagedMergeProber struct{ ps exec.PagedSource }

// MergeIndexProbe implements [exec.MergeIndexProber]: the probe of the paged
// index on (label, key), or nil when no index covers it. A label or key that
// was never created has no node to match, so its probe answers empty.
func (p pagedMergeProber) MergeIndexProbe(label, key string) exec.MergeIndexProbe {
	idx := exec.NewPagedNodeIndex(p.ps, label, key, nil)
	if _, _, err := idx.Resolve(context.Background()); err != nil {
		if !errors.Is(err, exec.ErrPagedIndexUnavailable) {
			p.ps.PagedReadFailed(err)
		}
		return nil
	}
	return idx
}
