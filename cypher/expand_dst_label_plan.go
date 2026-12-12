package cypher

// expand_dst_label_plan.go — pushing a far-endpoint label INTO the expansion
// (rmp #2629).
//
// # The defect
//
// `MATCH (:USER)-[:FRIEND]->(:USER) RETURN count(*)` spent most of its time in a
// per-row filter that re-checked the DESTINATION node's label. The reason is in
// the IR translator, not in a cost decision: [ir.Expand] carries no far-endpoint
// predicate at all (its fields are the child, the three variables, the path
// variable, the relationship types, the sibling relationships, the direction and
// IntoVar), and `matchApplyNodeFilter` in cypher/ir/match.go unconditionally
// wraps the freshly built Expand in
//
//	Selection{LabelPredicate(toVar, labels)}
//
// for every destination node pattern that carries a label. So the label was not
// "not pushed because the planner declined" — there was nowhere to push it TO,
// and nothing that would have pushed it.
//
// Measured at HEAD (2d8bb363), 2 000 :USER nodes, 79 172 :FRIEND edges, one
// process, no profiler: the plan was
//
//	CountRows → ColumnarFilter(rows=79172, removed=0) → columnarExpand → NodeByLabelScan[USER]
//
// and the filter removed NOTHING. A CPU profile of that query attributes 28.7% of
// all samples to the label predicate and a further 26.4% to
// [exec.Chunk.AppendRowFrom] — the filter compacting 79 172 surviving rows from
// the expansion's chunk into its own, so that a `count(*)` which reads no column
// could count them.
//
// # What this does
//
// It gives the destination label a place to live inside the traversal
// ([exec.DstAdmit]) and pushes it there for the one shape where doing so is
// provably neutral in every respect but cost: a SINGLE bare label predicate on
// the Expand's own ToVar, standing alone above the Expand. The Selection is then
// not built at all, so on the target shape the plan loses an operator:
//
//	CountRows → columnarExpand(dst :USER) → NodeByLabelScan[USER]
//
// # Why answer-equivalence is by construction and not by review
//
// The gate closure calls [lpg.ReadView.HasNodeLabelByID] — the SAME accessor both
// forms of the predicate it replaces resolve to. The columnar fast path
// (the label arm of [typedPred.evalChunk]) calls it directly; the boxed row fallback
// reaches it through [expr.LazyNodeValue.HasLabel] → [lazyNodeResolver.HasNodeLabel].
// One accessor, one snapshot, one answer.
//
// # The bitmap probe for a pure snapshot read (rmp #3333)
//
// HasNodeLabelByID pays a registry lookup, a shard RLock and a label-bag probe
// for EVERY destination: 7.7 % of Q054's CPU on Portal BASE. A pure snapshot
// read (a snapshot with transaction id zero) instead resolves each label's
// snapshot-corrected bitmap ONCE per statement, through the statement's label
// resolver and its memo ([lpgLabelResolver.statementLabelBitmap]), and probes it
// with a lock-free Contains.
//
// [lpg.Graph.LabelBitmapAsOfContext] answers "carried the label AND was live at
// S", where HasNodeLabelByID tests only the label bag. The two agree on every
// destination the gate can see, because a pure snapshot read expands over the
// pair built AS OF S, which holds no arc incident to a node not live at S
// (rmp #1790, #2293). TestExpandDstLabelPush_BitmapMatchesBagOnDeletedAndUncommitted
// pins that agreement on deleted and uncommitted nodes. Every other view — a
// write transaction's, which sees its own uncommitted writes, or a present-time
// one — keeps HasNodeLabelByID. A resolution that fails (the statement was
// cancelled while the bitmap was corrected) also falls back to it, so the gate
// never answers from a partial bitmap.
//
// # The row-mode push (rmp #3333)
//
// The same rewrite applies to the plain row-mode plan: a Selection whose whole
// predicate is a bare label test on the ToVar of the Expand directly below it
// becomes that Expand's destination gate, and the Filter is not built (see the
// Selection case of buildOperator). The predicate is the innermost one above the
// Expand, so applying it inside the Expand moves it earlier than no other
// predicate.
//
// # Why only ONE predicate
//
// Pushing a predicate into the expansion moves it EARLIER than every predicate
// that stays behind. For pure predicates that cannot change the result multiset —
// a conjunction of side-effect-free tests is commutative — but it can change
// which rows a later predicate is evaluated on at all, and therefore whether a
// later predicate's runtime error is reachable. Restricting the rewrite to a
// lone predicate removes the question instead of answering it, and covers the
// reported shape exactly: `(:A)-[:T]->(:B)` puts the source label in the scan
// leaf and leaves the destination label as the only Selection.
//
// # Gating
//
// Behind EngineOptions.DisableExpandLabelPush → Engine.expandLabelPushEnabled →
// buildOpts.expandLabelPushEnabled (default ENABLED), mirroring
// DisableMinLabelScan / DisableAnchorSwap. The knob exists so the differential
// test can obtain BOTH plans for one query; there is no other way to see the
// pre-change answer.

import (
	"context"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// expandDstLabelPushCount counts how many times a destination label has been
// pushed into an expansion instead of built as a Selection above it. Tests assert
// on it so an eligibility change cannot silently stop the rewrite firing — the
// runtime counter, never another rendering of the plan.
//
// Process-wide diagnostic counter, matching labelledHopRewriteCount and
// exec.ExpandIntoSeekCount.
var expandDstLabelPushCount atomic.Uint64

// expandDstLabelBitmapResolves counts the destination gates that resolved their
// labels' snapshot bitmaps (rmp #3333), so a test can prove the bitmap probe —
// not the label-bag fallback — answered. Process-wide and monotonic.
var expandDstLabelBitmapResolves atomic.Uint64

// ExpandDstLabelPushCount reports how many times the far-endpoint label push
// (rmp #2629) has fired since process start. It is a diagnostic seam for tests
// that must prove the rewrite actually happened — an EXPLAIN line proves the
// plan shape, this proves the decision — and for operational observability.
// Process-global and monotonic; callers snapshot it before and after a query
// rather than resetting it.
func ExpandDstLabelPushCount() uint64 { return expandDstLabelPushCount.Load() }

// expandDstLabels reports the labels pe requires of exp's destination, when pe is
// EXACTLY a bare label predicate on that destination variable and nothing else.
//
// It is deliberately as narrow as [matchAnchorSite]'s equivalent test: a
// LabelPredicate whose receiver is a plain [ast.Variable] naming exp.ToVar. A
// predicate over any other receiver, a conjunction, a property test, or a
// predicate on a hop whose destination is already bound (IntoVar non-empty, where
// ToVar names a synthetic column an equality Selection also reads) is refused.
func expandDstLabels(pe ast.Expression, exp *ir.Expand) ([]string, bool) {
	if exp == nil || exp.ToVar == "" || exp.IntoVar != "" {
		return nil, false
	}
	lp, isLP := pe.(*ast.LabelPredicate)
	if !isLP || len(lp.Labels) == 0 {
		return nil, false
	}
	recv, isVar := lp.Receiver.(*ast.Variable)
	if !isVar || recv.Name != exp.ToVar {
		return nil, false
	}
	return lp.Labels, true
}

// makeExpandDstLabelAdmit returns the [exec.DstAdmit] enforcing a conjunction of
// labels on an expansion's destination node id.
//
// Every label is tested with [lpg.ReadView.HasNodeLabelByID], which is the
// accessor both the columnar and the boxed form of the Selection this replaces
// resolve to — see the file comment. That is what makes the gate and the
// Selection answer-identical rather than merely intended to be.
//
// The pure-snapshot gate reads labels in place: it is the label list of the
// cached plan's own predicate ([expandDstLabels] returns the AST slice), which no
// consumer writes — a write would already race with every concurrent execution
// of the plan — so the per-execution copy bought nothing (rmp #3345, as rmp #3338
// found for an Expand's accepted types). The other gates still copy, exactly as
// the typed parse ([parseTypedPredicate]) does.
func makeExpandDstLabelAdmit(
	labels []string, g *lpg.ReadView[string, float64], labelSrc labelResolverIface,
) exec.DstAdmit {
	if g == nil || len(labels) == 0 {
		return nil
	}
	if ps := pagedOf(g); ps != nil {
		// Paged engine (task 3456): each destination's labels are read through a
		// node cursor at the statement's snapshot. A read failure is recorded on
		// the view, which fails the statement, and rejects the slot.
		want := make([]string, len(labels))
		copy(want, labels)
		return func(dst graph.NodeID) bool {
			ok, err := pagedNodeMatches(context.Background(), ps, uint64(dst), want, nil)
			if err != nil {
				ps.PagedReadFailed(err)
				return false
			}
			return ok
		}
	}
	if res := pureSnapshotLabelResolver(g, labelSrc); res != nil {
		b := &dstLabelBitmapAdmit{res: res, g: g, names: labels}
		return b.admit
	}
	if len(labels) == 1 {
		// The overwhelmingly common case, kept off the loop so the gate is one
		// call and no range setup per slot.
		name := labels[0]
		return func(dst graph.NodeID) bool { return g.HasNodeLabelByID(dst, name) }
	}
	want := make([]string, len(labels))
	copy(want, labels)
	return func(dst graph.NodeID) bool {
		for _, name := range want {
			if !g.HasNodeLabelByID(dst, name) {
				return false
			}
		}
		return true
	}
}

// pureSnapshotLabelResolver returns the statement's label resolver when g is a
// PURE snapshot read — a snapshot with transaction id zero — and the resolver
// reads that same snapshot through a statement memo, or nil otherwise.
func pureSnapshotLabelResolver(g *lpg.ReadView[string, float64], labelSrc labelResolverIface) *lpgLabelResolver {
	snap := g.Snapshot()
	if snap == nil || snap.TxID() != 0 {
		return nil
	}
	res, ok := labelSrc.(*lpgLabelResolver)
	if !ok || res == nil || res.memo == nil || res.g == nil || res.g.Snapshot() != snap {
		return nil
	}
	return res
}

// dstLabelInline is the number of label bitmaps a [dstLabelBitmapAdmit] holds
// without an allocation of their own.
const dstLabelInline = 2

// Resolution states of a [dstLabelBitmapAdmit].
const (
	dstBitmapsUnresolved uint32 = iota // no bitmap resolved; the next call tries
	dstBitmapsResolving                // one call is resolving; others use the bag
	dstBitmapsResolved                 // bms is published and read-only
)

// dstLabelBitmapAdmit is the destination gate of a pure snapshot read: each
// label's snapshot-corrected bitmap, resolved once on first use and probed per
// destination (rmp #3333). See the file comment for why it answers exactly as
// HasNodeLabelByID does on every destination the gate sees.
//
// The resolved bitmaps live in the gate's own buffer for up to [dstLabelInline]
// labels and the names are the plan's own, so a gate costs its own object and
// the bound method only (rmp #3345); the label copy and the published bitmap
// slice used to be three more allocations per hop per execution.
//
// It is safe for concurrent use. One caller at a time resolves — the one that
// moves state from unresolved to resolving — and publishes bms with the store
// of the resolved state; every other caller, and the resolver on a failed
// resolution (which resets the state so a later call tries again), answers
// from the label bag, which is answer-identical. bms is read only after a load
// observes the resolved state, and never written again.
type dstLabelBitmapAdmit struct {
	res   *lpgLabelResolver
	g     *lpg.ReadView[string, float64]
	names []string
	bms   []*roaring64.Bitmap
	state atomic.Uint32
	bmBuf [dstLabelInline]*roaring64.Bitmap
}

// admit is the [exec.DstAdmit].
func (a *dstLabelBitmapAdmit) admit(dst graph.NodeID) bool {
	if a.state.Load() != dstBitmapsResolved && !a.resolve() {
		return a.bagAdmit(dst)
	}
	for _, bm := range a.bms {
		if !bm.Contains(uint64(dst)) {
			return false
		}
	}
	return true
}

// resolve resolves every label's bitmap under the statement's context and
// reports whether bms is published. It reports false when another call is
// resolving, or when one resolution failed, in which case a later call tries
// again.
func (a *dstLabelBitmapAdmit) resolve() bool {
	if !a.state.CompareAndSwap(dstBitmapsUnresolved, dstBitmapsResolving) {
		return a.state.Load() == dstBitmapsResolved
	}
	var out []*roaring64.Bitmap
	if len(a.names) <= len(a.bmBuf) {
		out = a.bmBuf[:len(a.names)]
	} else {
		out = make([]*roaring64.Bitmap, len(a.names))
	}
	for i, name := range a.names {
		bm, err := a.res.statementLabelBitmap(name)
		if err != nil || bm == nil {
			clear(out)
			a.state.Store(dstBitmapsUnresolved)
			return false
		}
		out[i] = bm
	}
	a.bms = out
	a.state.Store(dstBitmapsResolved)
	expandDstLabelBitmapResolves.Add(1)
	return true
}

// bagAdmit is the HasNodeLabelByID answer, the gate every other view uses.
func (a *dstLabelBitmapAdmit) bagAdmit(dst graph.NodeID) bool {
	for _, name := range a.names {
		if !a.g.HasNodeLabelByID(dst, name) {
			return false
		}
	}
	return true
}

// pushDstLabelIntoExpand applies the far-endpoint label push to the row-mode
// plan (rmp #3333): when sel's whole predicate is a bare label test on the ToVar
// of the [ir.Expand] directly below it, and child — that Expand, built — is a
// plain [exec.Expand] carrying no destination gate yet, the labels become its
// gate and it reports true; the caller then returns child in place of a Filter.
// Otherwise it changes nothing and reports false.
func pushDstLabelIntoExpand(
	sel *ir.Selection, child exec.Operator, walker nodeWalkerIface,
	labelSrc labelResolverIface, bopts *buildOpts,
) bool {
	if bopts == nil || !bopts.expandLabelPushEnabled || sel.PredicateExpr == nil {
		return false
	}
	irExp, ok := sel.Child.(*ir.Expand)
	if !ok {
		return false
	}
	labels, pushable := expandDstLabels(sel.PredicateExpr, irExp)
	if !pushable {
		return false
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil {
		return false
	}
	exp, ok := exec.UnwrapProfiled(child).(*exec.Expand)
	if !ok || exp.HasDstAdmit() {
		return false
	}
	admit := makeExpandDstLabelAdmit(labels, lw.g, labelSrc)
	if admit == nil {
		return false
	}
	exp.WithDstAdmit(admit)
	expandDstLabelPushCount.Add(1)
	return true
}
