package cypher

// multilabel_seek_plan.go — the equality and key-set index seeks over a
// multi-label node pattern (rmp #2207).
//
// A multi-label pattern lowers to a label Selection over a single-label scan:
//
//	MATCH (a:A:B {name: 'x'})  →  Selection[a.name = 'x']
//	                                └─ Selection[LabelPredicate(a, [B])]
//	                                   └─ NodeByLabelScan[A]
//
// Both seeks used to require the property Selection's child to be a bare scan leaf,
// so this shape reached no index at all and scanned the label. [seekLeaf] also
// recognises the label Selection over the scan as a seek leaf. The seek then probes
// a label of the conjunction that has a covering index, and every posting must
// carry ALL the conjunction's labels: the unguarded build's admit check
// ([labelsAdmitFn]) and the snapshot-bound residual ([seekSnapshot.residualFor])
// both test each one. That intersects the seek's posting set with the labels'
// bitmaps by membership probes — O(P·k) for P postings and k labels — rather than
// materialising the k-way bitmap AND of label_intersect_plan.go, which costs
// O(|L|) in the smallest label. The seek subsumes both Selections, so the plan is
// the seek alone.
//
// The seeks are tried before the label intersection and the min-label re-anchor,
// the precedence label_intersect_plan.go already documents; a pattern no seek
// serves falls through to those unchanged.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// leafLabels names every label a multi-label seek leaf requires: the scanned label
// and the labels its LabelPredicate re-checks. The zero value describes a
// single-label leaf, whose one label the guard already carries.
type leafLabels struct {
	scan  string
	extra []string
}

// multi reports whether the leaf required more than its scanned label.
func (l leafLabels) multi() bool { return len(l.extra) > 0 }

// seekLeaf recognises the leaf an equality or key-set seek may subsume: a bare scan
// leaf (extra is nil), or a Selection whose predicate is a bare LabelPredicate on
// the node a NodeByLabelScan binds ([pickMinLabelShape]), in which case extra is the
// predicate's labels. scanLabel is "" for an unlabelled AllNodesScan.
func seekLeaf(child ir.LogicalPlan) (nodeVar, scanLabel string, extra []string, ok bool) {
	if nv, label, isScan := scanLeafNodeVar(child); isScan {
		return nv, label, nil, true
	}
	inner, isSel := child.(*ir.Selection)
	if !isSel {
		return "", "", nil, false
	}
	return pickMinLabelShape(inner)
}

// labelsAdmitFn is [labelAdmitFn] for a seek over label that replaced leaf: when
// the leaf was a multi-label conjunction, the returned check admits only nodes
// carrying every one of its labels.
func labelsAdmitFn(src labelResolverIface, label string, leaf leafLabels) (func(uint64) bool, bool) {
	if !leaf.multi() {
		return labelAdmitFn(src, label)
	}
	h, ok := src.(labelMembership)
	if !ok {
		return nil, false
	}
	return func(id uint64) bool {
		if !h.HasLabelByID(id, leaf.scan) {
			return false
		}
		for _, l := range leaf.extra {
			if !h.HasLabelByID(id, l) {
				return false
			}
		}
		return true
	}, true
}
