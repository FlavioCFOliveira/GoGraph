package migrate

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/keyident"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// window.go — the order in which the replay applies the operations of the tail.
//
// The previous engine logged one operation for each property value, and the paged engine
// writes a version of the whole entity for each change of it. Replayed one at a time, n
// values of one node would write n versions of up to n values: the new log grew with the
// square of n (rmp #4068). So the replay collects the operations of several old
// transactions, a window, and brings the property operations of one entity together; the
// commit path then writes those that follow one another as one version
// (pagedcommit.Backend.CommitOpsCreated).
//
// A property operation moves back, to the first one of its entity since the last operation
// that it may not pass:
//
//   - the operations of one entity keep their order among themselves;
//   - none passes the deletion of its node. A relationship needs no such rule: its handle
//     names nothing before it is created, and [replayer.collect] leaves out what comes after
//     its deletion;
//   - the operations that name relationships by their endpoints are not among them: the
//     replayer has made operations by handle of them (pairs.go);
//   - a constraint makes the order between entities matter, as when one node gives up a
//     unique value and another one takes it. So an operation on a constrained property key
//     keeps its place, and none passes it.
//
// The migration publishes the new store only when the whole tail is in it, so nobody sees a
// state between two windows.

const (
	// windowBytes is the size from which a window is applied. A window ends with an old
	// transaction, so it may be larger by one of them, which is in memory in any case.
	windowBytes = 8 << 20
	// opBytes is what one operation takes besides its strings and its value.
	opBytes = 256
	// maxKeptOps is the largest buffer of operations kept for the next window.
	maxKeptOps = 1 << 17
)

// opSize is about what op takes in memory.
func opSize[N comparable, W any](op *txn.Op[N, W]) int {
	return opBytes + len(op.Key) + len(op.Label) + valueSize(op.Value)
}

// valueSize is the size of the bytes that v refers to.
func valueSize(v lpg.PropertyValue) int {
	if s, ok := v.String(); ok {
		return len(s)
	}
	if b, ok := v.Bytes(); ok {
		return len(b)
	}
	n := 0
	if list, ok := v.List(); ok {
		for _, e := range list {
			n += opBytes/4 + valueSize(e)
		}
	}
	return n
}

// orderer brings together the property operations of each entity in a window.
type orderer[N comparable, W any] struct {
	constrained map[string]struct{}   // the property keys with a constraint
	nodes       *keyident.Map[N, int] // the first operation of the open group of a node
	rels        map[uint64]int        // and of a relationship, by the handle of its operations
	links       []link                // one per operation
}

// link places an operation in a group: a list that starts with its first operation.
type link struct {
	next, last int  // the next operation of the group, 0 for none; the last one, of the first
	moved      bool // it is not the first one, and goes out with it
}

// newOrderer returns the orderer of a store with the constraints of sets.
func newOrderer[N comparable, W any](keys *keyident.Keys[N], sets ...[]legacylog.ConstraintRecord) *orderer[N, W] {
	o := &orderer[N, W]{
		constrained: make(map[string]struct{}),
		nodes:       keyident.NewMap[N, int](keys), rels: make(map[uint64]int),
	}
	for _, set := range sets {
		for _, c := range set {
			o.constrained[c.Property] = struct{}{}
		}
	}
	return o
}

// order appends the operations of ops to dst in the order in which to apply them.
func (o *orderer[N, W]) order(dst, ops []txn.Op[N, W]) []txn.Op[N, W] {
	o.closeAll()
	o.links = o.links[:0]
	for i := range ops {
		op := &ops[i]
		o.links = append(o.links, link{last: i})
		switch op.Kind {
		case txn.OpSetNodeProperty, txn.OpDelNodeProperty:
			if _, ok := o.constrained[op.Key]; ok {
				o.closeAll()
			} else if first, ok := o.nodes.Get(op.Src); ok {
				o.join(first, i)
			} else {
				o.nodes.Set(op.Src, i)
			}
		case txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle:
			if first, ok := o.rels[op.Handle]; ok {
				o.join(first, i)
			} else {
				o.rels[op.Handle] = i
			}
		case txn.OpRemoveNode:
			o.nodes.Delete(op.Src)
		case txn.OpAddNode, txn.OpSetNodeLabel, txn.OpRemoveNodeLabel,
			txn.OpAddEdgeH, txn.OpSetEdgeLabelByHandle, txn.OpRemoveEdgeByHandle:
			// Property operations may pass these.
		default:
			o.closeAll()
		}
	}
	for i := range ops {
		if o.links[i].moved {
			continue
		}
		dst = append(dst, ops[i])
		for j := o.links[i].next; j != 0; j = o.links[j].next {
			dst = append(dst, ops[j])
		}
	}
	return dst
}

// join appends operation i to the group that starts with operation first.
func (o *orderer[N, W]) join(first, i int) {
	o.links[o.links[first].last].next = i
	o.links[first].last, o.links[i].moved = i, true
}

// closeAll ends every group.
func (o *orderer[N, W]) closeAll() {
	o.nodes.Clear()
	clear(o.rels)
}
