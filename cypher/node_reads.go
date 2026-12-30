package cypher

// node_reads.go — a statement reads a node once for the expressions of a row (rmp #4171).
//
// # What it saves
//
// A row carries a node as its id, and each property read resolved the version the
// snapshot sees, copied its record and parsed it again: `n.a > 1 AND n.b < 2` read n
// twice, and the projection, the grouping and the sort key above it once more each. 88 %
// of the whole-node reads of a statement touched a node it had read already
// (docs/benchmarks/needless-work-2026-12-30.md).
//
// # Where the node lives
//
// [nodeReads] belongs to one build of a statement ([buildOpts.nodeResolver]) and keeps the
// property cursor of the node read last, which has its labels too (rmp #4190). Every
// expression and every operator of the build asks it, so consecutive operators over one row
// share the read, and so do the rows of one node that follow each other, as an expansion
// gives them. It is one node and not a cache: 1,024 nodes made two workloads slower.
//
// # When the kept node answers
//
// For the same id at the same [mvcc.Snapshot], which is compared whole: start, transaction
// and command. What a snapshot sees never changes, so the answer is the one a new read
// would give. It is kept only by a statement that reads at a pinned snapshot
// ([buildOpts.pinnedRead]), never by one that writes. The snapshot is asked of the view for
// each read, as before, so a revoked or ended reader is found out at the same place, and
// once a read of the statement has failed nothing is kept.
//
// # What is kept
//
// A private copy of the labels and the property block, of one version: no page stays
// pinned, and every value handed out is copied from it. [exec.Project] gives the cursor back
// when it is closed.

import (
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

// nodeReads is the [expr.NodeResolver] of one build, with the node it read last.
//
// It is safe for concurrent use: idle hands the kept node to one reader at a time, and a
// reader that finds it taken reads for itself.
type nodeReads struct {
	ps   exec.PagedSource
	idle atomic.Pointer[keptNode] // nil while a reader holds the node, and when nothing is kept
	own  keptNode                 // what idle points at
	// scanned are the names whose integers need no test ([buildOpts.scannedNodes]).
	scanned map[string]struct{}
}

// bindsNode reports whether an integer in the column of the variable name is known to be a
// node of the snapshot, so that the store need not be asked. A nil receiver reports false.
func (n *nodeReads) bindsNode(name string) bool {
	if n == nil {
		return false
	}
	_, ok := n.scanned[name]
	return ok
}

// keptNode is a node and the cursor on its properties. Its holder owns it.
type keptNode struct {
	// pc is the cursor itself and not a pointer to it, which would be one object more for
	// each statement. open is that it was taken from the kernel and not given back.
	pc   kernel.PropertyCursor
	open bool
	snap mvcc.Snapshot
	id   uint64
	// held is that the fields describe the node id at snap: exists, and when it does pc
	// is on its properties.
	held, exists bool
}

// newNodeReads returns the node reads of a build over ps, which keep the last node when
// keep is set.
func newNodeReads(ps exec.PagedSource, keep bool) *nodeReads {
	n := &nodeReads{ps: ps}
	if keep {
		n.idle.Store(&n.own)
	}
	return n
}

// nodeReadsOf returns the node reads of the build bopts, made on the first call, or nil
// without a build. Like the rest of bopts, that call belongs to the goroutine that builds;
// a builder whose closures run elsewhere makes it before they do.
func nodeReadsOf(bopts *buildOpts, g *lpg.ReadView[string, float64]) *nodeReads {
	if bopts == nil {
		return nil
	}
	n, ok := bopts.nodeResolver.(*nodeReads)
	if !ok {
		n = newNodeReads(pagedOf(g), bopts.pinnedRead)
		n.scanned = bopts.scannedNodes()
		bopts.nodeResolver = n
	}
	return n
}

// nodeReaderOf returns the read of g that goes through the node reads of bopts.
func nodeReaderOf(bopts *buildOpts, g *lpg.ReadView[string, float64]) pagedRead {
	return nodeReadsOf(bopts, g).reader(pagedOf(g))
}

// reader returns the read of ps through n, which may be nil.
func (n *nodeReads) reader(ps exec.PagedSource) pagedRead {
	r := pagedReader(ps)
	r.reads = n
	return r
}

// NodeProperty implements [expr.NodeResolver].
func (n *nodeReads) NodeProperty(id uint64, key string) (expr.Value, bool) {
	return pagedNodeResolver{ps: n.ps, reads: n}.NodeProperty(id, key)
}

// HasNodeLabel implements [expr.NodeResolver].
func (n *nodeReads) HasNodeLabel(id uint64, label string) bool {
	return pagedNodeResolver{ps: n.ps, reads: n}.HasNodeLabel(id, label)
}

// HasNodeLabels is [pagedNodeResolver.HasNodeLabels].
func (n *nodeReads) HasNodeLabels(id uint64, labels []string) bool {
	return pagedNodeResolver{ps: n.ps, reads: n}.HasNodeLabels(id, labels)
}

// ReleaseReads implements [exec.ReadReleaser]: it gives the cursor back. A later read takes
// another one. A nil receiver does nothing.
func (n *nodeReads) ReleaseReads() {
	if n == nil {
		return
	}
	k := n.idle.Swap(nil)
	if k == nil {
		return // nothing is kept, or a reader holds it
	}
	if k.open {
		k.pc.Close()
	}
	*k = keptNode{}
	n.idle.Store(k)
}

// propertyCursor returns a cursor for one read of properties, and the kept node it belongs
// to or nil. The caller gives both to doneWith.
func (r pagedRead) propertyCursor() (*kernel.PropertyCursor, *keptNode) {
	if r.reads != nil {
		if k := r.reads.idle.Swap(nil); k != nil {
			if !k.open {
				k.pc, k.open = *r.ps.PagedKernel().PropertyCursor(), true
			}
			return &k.pc, k
		}
	}
	return r.ps.PagedKernel().PropertyCursor(), nil
}

// doneWith ends the read that propertyCursor began.
func (r pagedRead) doneWith(pc *kernel.PropertyCursor, k *keptNode) {
	if k != nil {
		r.reads.idle.Store(k)
		return
	}
	pc.Close()
}

// answers reports whether k is the node id at s. Once a read has failed it is not: the
// statement can only fail, and the context of r says so.
func (r pagedRead) answers(k *keptNode, id uint64, s mvcc.Snapshot) bool {
	return k != nil && k.held && k.id == id && k.snap == s && !s.Ended() && r.ctx.Err() == nil
}

// hold records in k, which may be nil, what a read of node id at s found.
func (k *keptNode) hold(id uint64, s mvcc.Snapshot, exists bool) {
	if k != nil {
		k.id, k.snap, k.held, k.exists = id, s, true, exists
	}
}

// drop makes k, which may be nil, hold no node. It comes before each read into the cursor,
// so that a read that fails leaves nothing behind.
func (k *keptNode) drop() {
	if k != nil {
		k.held = false
	}
}

// nodeProperties puts pc, the cursor of k, on the properties of node id and reports whether
// the node exists at the snapshot. An iteration over them begins with the first.
func (r pagedRead) nodeProperties(pc *kernel.PropertyCursor, k *keptNode, id uint64) (exists bool, err error) {
	s := r.ps.PagedSnapshot()
	if r.answers(k, id, s) {
		pc.Rewind()
		return k.exists, nil
	}
	k.drop()
	r.countRead(readWholeNode)
	exists, err = pc.InitNode(r.ctx, s, id)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	k.hold(id, s, exists)
	return exists, nil
}

// keptLabels appends the label tokens of node id to dst when the kept node is id at the
// snapshot; known is false when it is another, and exists whether the node exists.
func (r pagedRead) keptLabels(id uint64, dst []uint32) (toks []uint32, exists, known bool, err error) {
	if r.reads == nil {
		return dst, false, false, nil
	}
	k := r.reads.idle.Swap(nil)
	if k == nil {
		return dst, false, false, nil
	}
	defer r.reads.idle.Store(k)
	if !r.answers(k, id, r.ps.PagedSnapshot()) {
		return dst, false, false, nil
	}
	if k.exists {
		dst, err = k.pc.Labels(dst)
	}
	return dst, k.exists, true, err
}

// nodeExists reports whether id names a node at the snapshot. It reads the node's slot and
// version chain only, never its body (task 3580), takes no pooled cursor when the newest
// version decides (task 3604), and calls the kernel directly: it runs once per row and
// bound node (task 3610).
func (r pagedRead) nodeExists(id uint64) (bool, error) {
	s := r.ps.PagedSnapshot()
	if r.reads != nil {
		if k := r.reads.idle.Swap(nil); k != nil {
			known, exists := r.answers(k, id, s), k.exists
			r.reads.idle.Store(k)
			if known {
				return exists, nil
			}
		}
	}
	r.countRead(readNodeExistence)
	ok, err := r.ps.PagedKernel().NodeExists(r.ctx, s, id)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	return ok, nil
}

// checkNode is [pagedRead.nodeExists] for a caller that has no error to return.
func (r pagedRead) checkNode(id uint64) bool {
	ok, err := r.nodeExists(id)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok
}

// nodeReadKind is a kind of read that [nodeReadHook] is told of.
type nodeReadKind uint8

const (
	// readWholeNode is a read of the labels, the properties or both of a node
	// (record.Visibility.NodeProps).
	readWholeNode nodeReadKind = iota
	// readNodeExistence asks only whether a node exists.
	readNodeExistence
)

// nodeReadHook, when set, is told of each node read of this package's row readers. Only
// tests set it; they tell their own store by its kernel.
var nodeReadHook atomic.Pointer[func(*kernel.Kernel, nodeReadKind)]

func (r pagedRead) countRead(kind nodeReadKind) {
	if h := nodeReadHook.Load(); h != nil {
		(*h)(r.ps.PagedKernel(), kind)
	}
}

var (
	_ expr.NodeResolver = (*nodeReads)(nil)
	_ exec.ReadReleaser = (*nodeReads)(nil)
)
