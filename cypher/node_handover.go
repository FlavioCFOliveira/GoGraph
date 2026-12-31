package cypher

// node_handover.go — nodes that a scan or a seek has read, for the expressions above it (rmp
// #4144). The rules by which a kept node answers are in node_reads.go.

import (
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
)

// TakeScanned implements [nodeseam.Taker]: the node becomes a kept one.
func (n *nodeReads) TakeScanned(id uint64, s mvcc.Snapshot, v nodeseam.Version) { //nolint:gocritic // hugeParam: nodeseam.Taker passes the value; a pointer through the interface would move it to the heap
	ks := n.idle.Swap(nil)
	if ks == nil {
		return // nothing is kept, or a reader holds the nodes
	}
	defer n.idle.Store(ks)
	r := n.reader(n.ps)
	k := ks.place(id)
	if r.answers(k, id, s) {
		return
	}
	k.drop()
	k.take(n.ps)
	if err := nodeseam.Adopt(r.ctx, &k.pc, s, id, v, nil); err != nil {
		return // the snapshot has ended: the next read says so
	}
	k.hold(id, s, true)
	r.countRead(readNodeHandedOn)
	r.takeCells(k, v.Cells)
}

// takeCells gives k, which has just taken a version, what the test of the scan found in its block,
// c, which may be nil: the offsets are right for the copy too. When the scan looked for other
// properties than the build does, the first read of one begins a pass of its own.
func (r pagedRead) takeCells(k *keptNode, c *readseam.PropCells) {
	if c == nil || !k.held {
		return
	}
	if t := r.reads.own.table; slices.Equal(t.keys, c.Keys) {
		k.cells = *c
		k.cells.Keys = t.keys
	}
}

// BeginSeek implements [nodeseam.Taker].
func (n *nodeReads) BeginSeek() {
	if ks := n.idle.Swap(nil); ks != nil {
		if ks.sought != nil && ks.sought.full {
			ks.sought.reset()
		}
		n.idle.Store(ks)
	}
}

// TakeSought implements [nodeseam.Taker]: the node waits until an expression reads it.
func (n *nodeReads) TakeSought(id uint64, s mvcc.Snapshot, v nodeseam.Version) { //nolint:gocritic // hugeParam: nodeseam.Taker passes the value; a pointer through the interface would move it to the heap
	ks := n.idle.Swap(nil)
	if ks == nil {
		return
	}
	if ks.sought == nil {
		ks.sought, _ = soughtPool.Get().(*soughtNodes)
		if ks.sought == nil {
			ks.sought = new(soughtNodes)
		}
	}
	kept := ks.sought.add(id, s, &v)
	n.idle.Store(ks)
	if kept {
		n.reader(n.ps).countRead(readNodeHandedOn)
	}
}

// takeSought puts the cursor of k on node id when a seek at s has handed it on, and reports
// whether it did; else k stays as it is. The caller holds the kept nodes.
func (r pagedRead) takeSought(k *keptNode, id uint64, s mvcc.Snapshot) bool {
	b := r.reads.own.sought
	if b == nil || s.Ended() || r.ctx.Err() != nil {
		return false
	}
	labels, props, ok := b.get(id, s)
	if !ok {
		return false
	}
	k.drop()
	if nodeseam.Adopt(r.ctx, &k.pc, s, id, nodeseam.Version{Props: props}, labels) != nil {
		return false
	}
	k.hold(id, s, true)
	return true
}

// The bounds of what the seeks of a build hand on. A node beyond them is read again.
const (
	maxSoughtNodes = 1024
	maxSoughtBytes = 64 << 10
)

// soughtNodes holds the labels and the property blocks of nodes that seeks have found at one
// snapshot. It is owned by the holder of the kept nodes.
type soughtNodes struct {
	snap   mvcc.Snapshot
	nodes  []soughtNode // by id
	labels []uint32
	props  []byte
	full   bool // a node found no room; the next seek empties the buffer
}

// soughtNode says where labels and props hold the parts of node id.
type soughtNode struct {
	id                   uint64
	labels, props        uint32
	labelCount, propSize uint32
}

// soughtPool recycles the buffers, which are bounded and hold no pointer.
var soughtPool sync.Pool

func (b *soughtNodes) reset() {
	b.nodes, b.labels, b.props, b.full = b.nodes[:0], b.labels[:0], b.props[:0], false
}

// release gives b, which may be nil, back to the pool.
func (b *soughtNodes) release() {
	if b != nil {
		b.reset()
		b.snap = mvcc.Snapshot{}
		soughtPool.Put(b)
	}
}

// add copies the version v of node id at s, and reports whether it did.
func (b *soughtNodes) add(id uint64, s mvcc.Snapshot, v *nodeseam.Version) bool {
	if s.CID == mvcc.AllOwnWrites {
		return false // what it sees changes with each write
	}
	if b.snap != s {
		b.reset()
		b.snap = s
	}
	if b.full {
		return false
	}
	at, found := b.search(id)
	if found {
		return false // another seek found it: a snapshot sees one version
	}
	if len(b.nodes) == maxSoughtNodes || len(b.props)+len(v.Props)+4*(len(b.labels)+v.Labels.Count()) > maxSoughtBytes {
		b.full = true
		return false
	}
	nd := soughtNode{id: id, labels: uint32(len(b.labels)), props: uint32(len(b.props))}
	b.labels = v.Labels.Append(b.labels)
	b.props = append(b.props, v.Props...)
	nd.labelCount, nd.propSize = uint32(len(b.labels))-nd.labels, uint32(len(b.props))-nd.props
	b.nodes = slices.Insert(b.nodes, at, nd)
	return true
}

func (b *soughtNodes) search(id uint64) (int, bool) {
	return slices.BinarySearchFunc(b.nodes, id, func(n soughtNode, id uint64) int {
		switch {
		case n.id < id:
			return -1
		case n.id > id:
			return 1
		}
		return 0
	})
}

// has reports whether b, which may be nil, holds node id at s.
func (b *soughtNodes) has(id uint64, s mvcc.Snapshot) bool {
	if b == nil || b.snap != s {
		return false
	}
	_, ok := b.search(id)
	return ok
}

// get returns the labels and the property block of node id at s.
func (b *soughtNodes) get(id uint64, s mvcc.Snapshot) (labels []uint32, props []byte, ok bool) {
	if b.snap != s {
		return nil, nil, false
	}
	at, ok := b.search(id)
	if !ok {
		return nil, nil, false
	}
	n := &b.nodes[at]
	return b.labels[n.labels : n.labels+n.labelCount], b.props[n.props : n.props+n.propSize], true
}

// handNodes makes op, a scan or a seek of the variable name, hand its nodes to the reads of the
// build, when an expression of the plan reads the variable.
func (b *buildOpts) handNodes(op any, name string, g *lpg.ReadView[string, float64]) {
	if b == nil || g == nil || !b.keepsNodes() {
		return
	}
	if _, read := b.nodeUses().read[name]; read {
		nodeseam.SetTaker(op, nodeReadsOf(b, g))
	}
}

// handSought is [buildOpts.handNodes] for the seek of an equality, which stands for the first
// filter over the scan too: what only that filter reads, nobody reads any more.
func (b *buildOpts) handSought(op any, name string, g *lpg.ReadView[string, float64]) {
	if b == nil || g == nil || !b.keepsNodes() {
		return
	}
	if _, read := b.nodeUses().sought[name]; read {
		nodeseam.SetTaker(op, nodeReadsOf(b, g))
	}
}

// keysOnArrival makes the sort op evaluate the keys of a row while the nodes of the row are
// kept. A statement that writes evaluates them after the last row, as its writes require.
func (b *buildOpts) keysOnArrival(op *exec.Sort, keys []exec.SortKey, g *lpg.ReadView[string, float64]) {
	if b != nil && b.pinnedRead && g != nil && slices.ContainsFunc(keys, func(k exec.SortKey) bool { return k.Eval != nil }) {
		nodeseam.SetTaker(op, nodeReadsOf(b, g))
	}
}

// viewOfLabelSrc returns the view that src reads, or nil.
func viewOfLabelSrc(src labelResolverIface) *lpg.ReadView[string, float64] {
	if r, ok := src.(*lpgLabelResolver); ok {
		return r.g
	}
	return nil
}
