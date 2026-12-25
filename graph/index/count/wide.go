package count

import (
	"iter"
	"slices"
)

// WideLabels is the largest number of labels a node can carry and still be
// counted by D and T (docs/storage-format-v1.md §12.7). A node with more is
// wide.
//
// T holds one counter for each pair of labels of the two ends of a relationship,
// so without a limit one relationship between two nodes with 3,000 labels
// changes 18 million counters. With it, one relationship changes at most
// 2,178 counters besides its dense degrees.
//
// The value is part of the on-disk format: a store counted with another value
// holds other D and T counters.
const WideLabels = 32

// Narrow returns the labels under which D and T count a relationship end: the
// labels of the node, or none for a wide node. Everything that derives D or T
// from labels goes through it.
func Narrow(labels []uint32) []uint32 {
	if len(labels) > WideLabels {
		return nil
	}
	return labels
}

// NodeKeys returns the counters a node with the given distinct labels
// contributes 1 to: the node count, the node count of each label and, for a
// wide node, WIDE(any) and WIDE of each label.
func NodeKeys(labels []uint32) iter.Seq[Key] {
	return func(yield func(Key) bool) {
		if !yield(NodesKey()) {
			return
		}
		for _, l := range labels {
			if !yield(NodesByLabelKey(l)) {
				return
			}
		}
		for k := range wideKeys(labels) {
			if !yield(k) {
				return
			}
		}
	}
}

// wideKeys returns the WIDE counters of a node with the given labels: none
// unless the node is wide.
func wideKeys(labels []uint32) iter.Seq[Key] {
	return func(yield func(Key) bool) {
		if len(labels) <= WideLabels || !yield(WideKey(AnyLabel)) {
			return
		}
		for _, l := range labels {
			if !yield(WideKey(l)) {
				return
			}
		}
	}
}

// RelKeys returns the counters a relationship of type t from a node with labels
// src to a node with labels dst contributes 1 to: E(t), E(any), D(a, t|any,
// OUT) for a in src, D(b, t|any, IN) for b in dst, and T(a, t|any, b). A wide
// end counts as an end without labels ([Narrow]). withEdges selects the E
// counters, which a label change leaves unchanged.
func RelKeys(src []uint32, t uint32, dst []uint32, withEdges bool) iter.Seq[Key] {
	src, dst = Narrow(src), Narrow(dst)
	return func(yield func(Key) bool) {
		for _, rt := range [2]uint32{t, AnyType} {
			if withEdges && !yield(EdgesKey(rt)) {
				return
			}
			for _, a := range src {
				if !yield(DegreeSumKey(a, rt, DirOut)) {
					return
				}
			}
			for _, b := range dst {
				if !yield(DegreeSumKey(b, rt, DirIn)) {
					return
				}
			}
			for _, a := range src {
				for _, b := range dst {
					if !yield(TripleKey(a, rt, b)) {
						return
					}
				}
			}
		}
	}
}

// AddNode adds delta to every counter of a node with the given labels.
func (t *TxDeltas) AddNode(labels []uint32, delta int64) {
	for k := range NodeKeys(labels) {
		t.Add(k, delta)
	}
}

// AddRelabel moves the node counters of a node whose sorted label set changes
// from oldL to newL. It touches the counters of the labels that differ; the
// WIDE counters of every label only when the change makes the node wide or
// narrow.
func (t *TxDeltas) AddRelabel(oldL, newL []uint32) {
	wasWide, isWide := len(oldL) > WideLabels, len(newL) > WideLabels
	change := func(from, to []uint32, delta int64) {
		for _, l := range from {
			if _, kept := slices.BinarySearch(to, l); kept {
				continue
			}
			t.Add(NodesByLabelKey(l), delta)
			if wasWide && isWide {
				t.Add(WideKey(l), delta)
			}
		}
	}
	change(oldL, newL, -1)
	change(newL, oldL, 1)
	if wasWide == isWide {
		return
	}
	for k := range wideKeys(oldL) {
		t.Add(k, -1)
	}
	for k := range wideKeys(newL) {
		t.Add(k, 1)
	}
}
