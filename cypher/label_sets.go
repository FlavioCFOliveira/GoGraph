package cypher

// label_sets.go — the label sets of the ends of many relationships, at one snapshot.
//
// A graph has few distinct sets of labels, and many relationships between nodes of the same
// two sets. A pass over relationships numbers the sets, so that it does the work that depends
// on the labels once for each pair of sets, not once for each relationship.

import (
	"context"
	"encoding/binary"
	"fmt"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

const (
	// labelSetNodes is how many nodes the labelSets of a long pass remembers. The ends of
	// consecutive relationships repeat, and those of a node with many relationships most of all.
	labelSetNodes = 1 << 12
	// labelSetBytes approximates what one set holds beside its labels: a map entry, a string
	// and a slice header.
	labelSetBytes = 96
)

// labelSets reads the labels of nodes at one snapshot and numbers the distinct sets in the
// order they are met. Its memory is charged to the statement in the context it was made with.
// It is owned by one goroutine, which closes it.
type labelSets struct {
	nc     *kernel.NodeCursor
	ids    map[string]uint32
	sets   [][]uint32 // ascending labels, by number
	recent []nodeLabelSet
	labels []uint32
	key    []byte
	mem    memtrack.Local
	s      mvcc.Snapshot
}

// nodeLabelSet is a node and the number of its set. Node 0 does not exist.
type nodeLabelSet struct {
	node uint64
	set  uint32
}

// newLabelSets returns a labelSets that remembers the sets of up to remember nodes.
func newLabelSets(ctx context.Context, k *kernel.Kernel, s mvcc.Snapshot, remember int) *labelSets {
	l := &labelSets{nc: k.NodeCursor(), ids: map[string]uint32{}, recent: make([]nodeLabelSet, remember), s: s}
	l.mem.Bind(memtrack.FromContext(ctx))
	return l
}

func (l *labelSets) close() {
	l.nc.Close()
	l.mem.Close()
}

// remember makes l remember the sets of many nodes when the statement has the memory for it, else of few.
func (l *labelSets) remember(few, many uint64) {
	if many <= few || !l.mem.TryGrow(int64(many)*int64(unsafe.Sizeof(nodeLabelSet{}))) {
		many = few
	}
	l.recent = make([]nodeLabelSet, many)
}

// of returns the number of the label set of node.
func (l *labelSets) of(ctx context.Context, node uint64) (uint32, error) {
	r := &l.recent[node%uint64(len(l.recent))]
	if r.node == node {
		return r.set, nil
	}
	l.labels = l.labels[:0]
	ok, err := l.nc.Single(ctx, l.s, node)
	if err == nil && ok {
		l.labels, err = l.nc.Labels(l.labels)
	}
	if err != nil {
		return 0, fmt.Errorf("cypher: labels of node %d: %w", node, err)
	}
	l.key = l.key[:0]
	for _, id := range l.labels {
		l.key = binary.LittleEndian.AppendUint32(l.key, id)
	}
	set, known := l.ids[string(l.key)]
	if !known {
		if err := l.mem.Grow(int64(2*len(l.key)) + labelSetBytes); err != nil {
			return 0, err
		}
		set = uint32(len(l.sets))
		l.sets = append(l.sets, append([]uint32(nil), l.labels...))
		l.ids[string(l.key)] = set
	}
	*r = nodeLabelSet{node: node, set: set}
	return set, nil
}
