package count

import (
	"iter"
	"slices"
)

// WideLabels is the largest number of labels a node can carry without being wide
// (docs/storage-format-v1.md §12.7). The value is part of the on-disk format: a store
// counted with another value holds other WIDE counters.
const WideLabels = 32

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

// AddNode adds delta to every counter of a node with the given labels.
func (t *TxDeltas) AddNode(labels []uint32, delta int64) {
	for k := range NodeKeys(labels) {
		t.Add(k, delta)
	}
}

// AddRel adds delta to the counters of a relationship of type rt, E(rt) and E(any). The
// DEGREE counters of its ends follow the dense adjacency (store/record).
func (t *TxDeltas) AddRel(rt uint32, delta int64) {
	t.Add(EdgesKey(rt), delta)
	t.Add(EdgesKey(AnyType), delta)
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
