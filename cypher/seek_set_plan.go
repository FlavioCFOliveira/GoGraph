package cypher

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	sindex "github.com/FlavioCFOliveira/GoGraph/store/index"
)

// Recognising a key SET and serving it with one seek (task #2183).
//
// correlated_seek_plan.go turns an UNWIND-bound key into a disjunction of
// equalities on one property, pushed into the inner arm of an Apply:
//
//	Selection(a.name = k)                                  <- retained
//	└─ CartesianProduct
//	   ├─ Unwind [k := ['name-7', 'name-9']]
//	   └─ Selection(a.name = 'name-7' OR a.name = 'name-9') <- pushed
//	      └─ NodeByLabelScan [a:P]
//
// This file recognises that pushed disjunction, the same one written in a WHERE, and
// `a.name IN list`, and replaces the scan with a single [exec.NodeByIndexSeekSet] — one
// probe per distinct key, merged into one ascending NodeID run.
//
// # The cost gate is mandatory, and why
//
// The #2181 spike measured that the plan being replaced costs Θ(N + rows), not the
// Θ(rows·N) the audit had recorded: the Apply materialises the label scan ONCE and
// joins the keys against it. A 300× increase in key count cost 12 % at N=5 000 and
// nothing measurable at N=20 000.
//
// The consequence is that the gain is N/rows, not N per row: about 3 000× for a
// single key, ~10× for 300 keys, and NOTHING once the key count approaches the
// label population. An ungated rewrite would therefore REGRESS wide-key queries —
// it would pay for one probe per key and arrive at a posting list the size of the
// scan it replaced. The gate is what makes this rewrite safe, not what makes it
// tidy.
//
// The gate reuses the range seek's policy rather than inventing a second one
// (rangeSeekMinLabelPopulation, rangeSeekMaxSelectivity), and the quantity it
// tests is COUNTED, not estimated — the index entries of the keys, which are the entries that
// the seek reads — so it needs no margin for estimation error. That is the same property
// that made the range seek's gate provably non-regressing.
//
// Two things are gated, both at plan time:
//
//  1. The label population must reach the floor. Below it a scan is a few
//     microseconds and an index descent cannot win.
//  2. The merged posting count must stay within the selectivity ceiling. This does
//     NOT require probing: the distinct keys are on one property, so a node matches
//     at most one of them, which makes the per-key counts DISJOINT and their
//     sum the whole count. So the whole decision is made before a single posting
//     list is built. The operator of the plan gets no budget of its own
//     ([newPagedSeekSet]).
//
// # An unclaimed hint must be dropped, not evaluated
//
// The pushed disjunction is a hint. When the gate declines it, leaving the hint in
// place would cost Θ(k·N) predicate evaluations to re-establish what the retained
// Selection already establishes. Measured at N=20 000 with 2 001 keys: 2 952 ms
// with the hint evaluated against 19.4 ms with it dropped. The build drops it (see
// planCacheEntry.pushedSeekHints) and EXPLAIN renders the dropped shape, so the
// declined plan is structurally identical to the plan that existed before this
// rewrite — which is what makes the gate non-regressing in fact and not only in
// principle.
//
// # Result-identity
//
// The seek stands for the Selection it is built from, so its answer must be the answer of
// the predicate: no node too few and none too many. The paged index gives that for each kind
// of key it can be asked for: it holds the values of every kind, and a seek of one key returns
// the nodes whose value equals it under openCypher `=`, an integer and a float of the same
// number and two DateTime of one instant among them, each checked against the version the
// snapshot sees. A set is declined, and the scan answers it, when one of its keys is not of
// that sort ([seekSetKeys]). The outer Selection that correlated_seek_plan.go keeps above the
// Apply stays where it is.
//
// `IN` over a list of constants is the same predicate as the disjunction: it is TRUE when
// one element equals the value, and a filter drops the row on FALSE and on NULL alike. So a
// NULL element adds nothing, and an empty list gives no row.

// tryBuildIndexSeekSetFromSelection inspects a Selection whose predicate is a disjunction of
// equalities on one property of a scanned node, or an `IN` over a list literal or a list
// parameter, and returns a key-set seek when an index covers the property and the cost gate
// allows it.
//
// ok is false whenever the rewrite does not apply, which the caller treats as
// "build the child scan instead". An over-budget key set is one such case, not an
// error: the scan is the correct and cheaper answer. EXPLAIN calls it too, and everything it
// decides on comes from its arguments and from g, so both get one answer.
// bopts supplies the rmp #2814 condition the key-set seek shares with the
// single-key seek it sits behind: the DisableIndexSeek kill switch. A nil
// bopts declines, exactly as in
// [tryBuildIndexSeekFromSelection] and for the same reason.
func tryBuildIndexSeekSetFromSelection(
	sel *ir.Selection,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	g *lpg.ReadView[string, float64],
	bopts *buildOpts,
) (exec.Operator, bool) {
	if bopts == nil || !bopts.indexSeekEnabled {
		return nil, false
	}
	ps := pagedOf(g)
	if sel.PredicateExpr == nil || idxMgr == nil || ps == nil {
		return nil, false
	}
	// A bare scan leaf, or a multi-label conjunction over one (rmp #2207); see
	// [tryBuildIndexSeekFromSelection].
	nodeVar, scanLabel, extra, ok := seekLeaf(sel.Child)
	if !ok || scanLabel == "" {
		return nil, false
	}
	// Planner hints (rmp #2165): USING SCAN forbids the seek; USING INDEX admits
	// only its own label and property, and lifts the size gate.
	if bopts.hints.forbidsIndex(nodeVar) {
		return nil, false
	}
	hint, _ := bopts.hints.indexHint(nodeVar)
	// No registered index covers this Selection at the current catalog epoch
	// (rmp #3099).
	if bopts.selectionUncovered(sel, idxMgr) {
		return nil, false
	}
	// Size-gate BEFORE extracting the keys. Extraction boxes one expr.Value per
	// disjunct and builds a deduplication map over them, and this runs on EVERY
	// build — that is, once per query execution. Paying O(k) allocation only to
	// reject the set is a measurable regression on the declined path: at N=20 000
	// with 2 001 keys it cost 20.2 ms against 15.7 ms for the same query before this
	// rewrite existed, and 6 021 extra allocations, almost exactly 3 per key.
	//
	// This is §3.3's third condition in docs/design-correlated-seek.md — "decline
	// when the key set exceeds a bound, which is the same condition seen from the
	// input side" — and it makes the plan-time cost of a rejected set O(1).
	//
	// It is a genuine approximation, unlike the posting-count gate: k distinct keys
	// can exceed the budget while matching few nodes, so a set of mostly-absent keys
	// that WOULD have passed the exact gate is declined here. That set is answered
	// by the scan, which is correct and, for a set that large, close to what the
	// seek would have cost anyway.
	n, ok := seekSetSize(sel.PredicateExpr, params)
	if !ok {
		return nil, false
	}
	var leaf leafLabels
	if len(extra) > 0 {
		leaf = leafLabels{scan: scanLabel, extra: extra}
	}
	var (
		propKey   string
		keys      []expr.Value
		vals      []lpg.PropertyValue // of keys
		extracted bool
	)
	for i := 0; i <= len(extra); i++ {
		label := scanLabel
		if i > 0 {
			label = extra[i-1]
		}
		if hint != nil && hint.label != label {
			continue
		}
		budget, ok := pagedLabelBudget(bopts.context(), ps, label)
		if hint != nil {
			budget, ok = math.MaxUint64/2, true
		}
		if !ok || uint64(n) > budget {
			continue
		}
		if !extracted {
			if propKey, keys, extracted = extractKeySetFromAST(sel.PredicateExpr, nodeVar, params); !extracted {
				return nil, false
			}
			if keys, vals, ok = seekSetKeys(keys); !ok {
				return nil, false
			}
		}
		if hint != nil && hint.prop != propKey {
			return nil, false
		}
		// The catalogue decides that an index is there; the store decides whether the
		// reader's snapshot may use it, and declines the count otherwise.
		if !hasSeekSetIndex(idxMgr, label, propKey) ||
			!pagedPostingCountWithinBudget(bopts.context(), ps, label, propKey, vals, budget) {
			continue
		}
		// The paged index checks the label and every leaf label of each candidate
		// (rmp #2423, task 3455).
		op := newPagedSeekSet(ps, label, propKey, leaf, keys)
		bopts.handSought(op, nodeVar, g)
		bopts.bindLeaf(sel, schema, nodeVar)
		bopts.hints.claimIndex(nodeVar, label, propKey)
		return op, true
	}
	return nil, false
}

// seekSetSize returns how many keys the predicate e offers to a key-set seek, duplicates
// included, without a look at any of them; ok is false when e is no such predicate. The list
// of an `IN` tells its length, so that a long one is declined at no cost.
//
// A single equality is the ordinary seek's business; routing it here would add the
// set operator's merge for no gain. That seek knows no `IN`, so a list of one key comes here.
func seekSetSize(e ast.Expression, params map[string]expr.Value) (int, bool) {
	if in, isIn := inList(e); isIn {
		return boundListLength(in.Right, params)
	}
	n, ok := countOrDisjuncts(e)
	return n, ok && n >= 2
}

// inList returns e when it is an `IN`.
func inList(e ast.Expression) (*ast.BinaryOp, bool) {
	in, ok := e.(*ast.BinaryOp)
	return in, ok && in.Operator == "IN"
}

// seekSetKeys returns the distinct keys of a set without its NULLs, which match nothing, and
// their stored forms. ok is false when a key is none that the paged index can be trusted
// with: a value that no property can hold (a map, a node, a list that holds a list or a
// NULL), or a point with a NaN coordinate, which equals nothing but has an index entry equal
// to itself. A key that the index does not seek, a list with numbers in it for example, is
// found by the count ([pagedPostingCountWithinBudget]).
func seekSetKeys(keys []expr.Value) (distinct []expr.Value, vals []lpg.PropertyValue, ok bool) {
	distinct, vals = make([]expr.Value, 0, len(keys)), make([]lpg.PropertyValue, 0, len(keys))
	// The encodings of the keys so far lie one after the other in enc. A few are compared one by one.
	const few = 8
	var seen map[string]struct{}
	if len(keys) > few {
		seen = make(map[string]struct{}, len(keys))
	}
	var encBuf [128]byte
	var endBuf [few]int
	enc, ends := encBuf[:0], endBuf[:0]
	for _, k := range keys {
		if k == nil || k.Kind() == expr.KindNull {
			continue
		}
		v, storable := exprValueToLPGProp(k)
		if !storable || holdsNaNPoint(k) {
			return nil, nil, false
		}
		var err error
		if seen != nil {
			enc = enc[:0]
		}
		from := len(enc)
		if enc, err = sindex.AppendKey(enc, v); err != nil {
			return nil, nil, false // the store refuses the value
		}
		if seen != nil {
			if _, dup := seen[string(enc)]; dup {
				continue
			}
			seen[string(enc)] = struct{}{}
		} else {
			start := 0
			dup := slices.ContainsFunc(ends, func(end int) bool {
				one := enc[start:end]
				start = end
				return bytes.Equal(one, enc[from:])
			})
			if dup {
				enc = enc[:from]
				continue
			}
			ends = append(ends, len(enc))
		}
		distinct, vals = append(distinct, k), append(vals, v)
	}
	return distinct, vals, true
}

// holdsNaNPoint reports whether v is a point with a NaN coordinate, or a list that holds one.
func holdsNaNPoint(v expr.Value) bool {
	switch x := v.(type) {
	case expr.PointValue:
		return math.IsNaN(x.X) || math.IsNaN(x.Y) || math.IsNaN(x.Z)
	case expr.ListValue:
		return slices.ContainsFunc(x, holdsNaNPoint)
	}
	return false
}

// hasSeekSetIndex reports whether the catalogue has a hash or a btree index bound to (label,
// propKey). The paged store keeps both as one ordered tree with the values of every kind
// (D10a).
func hasSeekSetIndex(idxMgr *index.Manager, label, propKey string) bool {
	for _, name := range idxMgr.ListIndexes() {
		sub, err := idxMgr.GetIndex(name)
		if err == nil && (sub.Kind() == "hash" || sub.Kind() == "btree") && indexCoversNode(sub, label, propKey) {
			return true
		}
	}
	return false
}

// countOrDisjuncts counts the operands of a chain of OR without allocating.
//
// ok is false once the count passes maxSeekSetDisjuncts, so a pathologically wide
// disjunction cannot make the counter itself the cost. The bound is far above any
// budget the selectivity ceiling can produce for a graph that fits in memory, so it
// never rejects a set the gate would have accepted.
func countOrDisjuncts(e ast.Expression) (int, bool) {
	binOp, isOr := e.(*ast.BinaryOp)
	if !isOr || (binOp.Operator != "OR" && binOp.Operator != "or") {
		return 1, true
	}
	l, ok := countOrDisjuncts(binOp.Left)
	if !ok {
		return 0, false
	}
	r, ok := countOrDisjuncts(binOp.Right)
	if !ok || l+r > maxSeekSetDisjuncts {
		return 0, false
	}
	return l + r, true
}

// maxSeekSetDisjuncts caps the disjunction width countOrDisjuncts will count.
const maxSeekSetDisjuncts = 1 << 20

// pagedPostingCountWithinBudget is the posting half of the gate ([pagedPostingCount]).
func pagedPostingCountWithinBudget(ctx context.Context, ps exec.PagedSource, label, prop string, vals []lpg.PropertyValue, budget uint64) bool {
	_, ok := pagedPostingCount(ctx, ps, label, prop, vals, budget)
	return ok
}

// pagedPostingCount returns the number of index entries of a key set: the entries of each of the
// distinct vals in the paged node index on (label, prop) at the reader's snapshot, old
// versions included ([exec.PagedPropIndex.CountRange]), and the running total stops past
// budget. The keys are on one property, so their sum is an upper bound of the
// merged result's size, and the number of entries the seek reads. ok is false, which leaves
// the answer to the scan, for an index that the store cannot serve at the snapshot and for a
// key that the index does not seek ([sindex.ErrUnsupportedSeek]): each such key would read the
// whole label. A read failure ends the statement ([planReadFailed]).
func pagedPostingCount(ctx context.Context, ps exec.PagedSource, label, prop string, vals []lpg.PropertyValue, budget uint64) (total uint64, ok bool) {
	idx := exec.NewPagedNodeIndex(ps, label, prop, nil)
	for _, v := range vals {
		b := &sindex.Bound{Value: v}
		n, exact, err := idx.CountRange(ctx, b, b, budget-total)
		if err != nil && !errors.Is(err, sindex.ErrUnsupportedSeek) {
			planReadFailed(ps, err)
			return 0, false
		}
		if err != nil || !exact {
			return 0, false
		}
		total += n
	}
	return total, true
}

// pagedLabelBudget is the population half of the seek gates on the paged
// engine: the durable N(label) counter at the reader's snapshot, the shared
// population floor and selectivity ceiling applied. ok is false when the
// counter declines (D24) or the label is too small for a seek to win.
func pagedLabelBudget(ctx context.Context, ps exec.PagedSource, label string) (uint64, bool) {
	n, exact := pagedNodeCount(ctx, ps, label)
	if !exact || n < int64(rangeSeekMinLabelPopulation) {
		return 0, false
	}
	budget := uint64(float64(n) * rangeSeekMaxSelectivity)
	if budget == 0 {
		return 0, false
	}
	return budget, true
}

// extractKeySetFromAST returns the property and the key values of a predicate
// that is a disjunction of equalities on ONE property of nodeVar, or an `IN` of such a
// property over a list of constants ([inListKeys]).
//
// Every disjunct must be such an equality on the SAME property. A disjunction
// mixing properties, or carrying any other predicate, describes a union of
// different access paths and is declined: serving part of it with a seek would
// leave the rest to a scan, which is two access paths for one predicate.
//
// A key that resolves to NULL is retained in the returned set; [seekSetKeys] drops it.
func extractKeySetFromAST(
	predExpr ast.Expression,
	nodeVar string,
	params map[string]expr.Value,
) (propKey string, keys []expr.Value, ok bool) {
	if in, isIn := inList(predExpr); isIn {
		return inListKeys(in, nodeVar, params)
	}
	var buf [8]ast.Expression
	disjuncts := orDisjuncts(buf[:0], predExpr)
	if len(disjuncts) < 2 {
		return "", nil, false
	}
	keys = make([]expr.Value, 0, len(disjuncts))
	for _, d := range disjuncts {
		pk, v, got := extractEqFromAST(d, nodeVar, params)
		if !got {
			// A null-literal key is not a "literal" to astLiteralToValue, which
			// serves several other callers and is left alone. Recognised here
			// instead: within a key set a NULL matches nothing, so the set stays
			// servable.
			pk, got = nullKeyEquality(d, nodeVar)
			if !got {
				return "", nil, false
			}
			v = expr.Null
		}
		if propKey == "" {
			propKey = pk
		} else if pk != propKey {
			return "", nil, false
		}
		keys = append(keys, v)
	}
	return propKey, keys, true
}

// inListKeys returns the property and the elements of `nodeVar.prop IN list`, where list is a
// parameter bound to a list, or a list literal of constants. The elements of a literal are
// parameters too once the plan cache has taken the constants out of the text. Any other list
// is declined: its elements are not known when the plan is built.
func inListKeys(in *ast.BinaryOp, nodeVar string, params map[string]expr.Value) (propKey string, keys []expr.Value, ok bool) {
	if propKey, ok = propertyKeyOf(in.Left, nodeVar); !ok {
		return "", nil, false
	}
	switch list := in.Right.(type) {
	case *ast.Parameter:
		keys, ok = params[list.Name].(expr.ListValue)
		return propKey, keys, ok
	case *ast.ListLiteral:
		keys = make([]expr.Value, len(list.Elements))
		for i, el := range list.Elements {
			if _, isNull := el.(*ast.NullLiteral); isNull {
				continue // nil is NULL
			}
			v, err := astLiteralToValue(el, params)
			if err != nil {
				return "", nil, false
			}
			keys[i] = v
		}
		return propKey, keys, true
	}
	return "", nil, false
}

// nullKeyEquality matches `nodeVar.prop = null` in either operand order and
// returns the property key.
func nullKeyEquality(e ast.Expression, nodeVar string) (propKey string, ok bool) {
	binOp, isBin := e.(*ast.BinaryOp)
	if !isBin || binOp.Operator != "=" {
		return "", false
	}
	for _, cand := range [2]struct{ propSide, other ast.Expression }{
		{binOp.Left, binOp.Right},
		{binOp.Right, binOp.Left},
	} {
		if _, isNull := cand.other.(*ast.NullLiteral); !isNull {
			continue
		}
		prop, isProp := cand.propSide.(*ast.Property)
		if !isProp {
			continue
		}
		if recv, isVar := prop.Receiver.(*ast.Variable); isVar && recv.Name == nodeVar {
			return prop.Key, true
		}
	}
	return "", false
}

// orDisjuncts appends the operands of a chain of OR to dst. A predicate that is not
// an OR is its own operand, so callers need no special case.
func orDisjuncts(dst []ast.Expression, e ast.Expression) []ast.Expression {
	binOp, ok := e.(*ast.BinaryOp)
	if !ok || (binOp.Operator != "OR" && binOp.Operator != "or") {
		return append(dst, e)
	}
	return orDisjuncts(orDisjuncts(dst, binOp.Left), binOp.Right)
}

// seekClaimsHint reports whether some index access path would claim sel, the
// pushed seek hint.
//
// It is the EXPLAIN-side counterpart of the build's decision, and it asks the same
// two questions in the same order the build asks them, so the rendered tree cannot
// disagree with the built one: the single-key seek first, then the key set.
func seekClaimsHint(
	sel *ir.Selection,
	params map[string]expr.Value,
	idxMgr *index.Manager,
	g *lpg.ReadView[string, float64],
) bool {
	// See the EXPLAIN-rendering note in [explainWithIndexesNode] for why this
	// renderer passes indexSeekEnabled: true (rmp #2814).
	renderOpts := &buildOpts{indexSeekEnabled: true}
	if op, fired, err := tryBuildIndexSeekFromSelection(sel, params, make(map[string]int), idxMgr, labelSrcFromView(g), renderOpts); err == nil && fired && op != nil {
		return true
	}
	_, fired := tryBuildIndexSeekSetFromSelection(sel, params, make(map[string]int), idxMgr, g, renderOpts)
	return fired
}
