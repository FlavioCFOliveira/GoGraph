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
// # Where the nodes live
//
// [nodeReads] belongs to one build of a statement ([buildOpts.nodeResolver]) and keeps the
// property cursors of the nodes read last, which have their labels too (rmp #4190). Every
// expression and every operator of the build asks it, so consecutive operators over one row
// share the read, and so do the rows of one node that follow each other, as an expansion
// gives them. It keeps one node for each variable that the plan reads, [maxKeptNodes] at
// most (rmp #4144): `(p)-[]->(f) WHERE p.age < f.age` reads p once for all its rows. A read
// of another node takes the place of the one used longest ago. It is no cache by id: only
// the nodes of the present row are read again, and 1,024 nodes made two workloads slower.
//
// # Who fills it
//
// A read of an expression does, and also the scan or the seek that finds a node: these read
// the version of the node to check their index entry, and hand it on ([nodeseam.Taker])
// when an expression of the plan reads the variable ([buildOpts.nodeUses]). A seek finds all
// its nodes before the first goes out, so they wait in a small buffer ([soughtNodes]).
//
// # When a kept node answers
//
// For the same id at the same [mvcc.Snapshot], which is compared whole: start, transaction
// and command. What a snapshot sees never changes, so the answer is the one a new read
// would give. The source is not asked for its snapshot while that is known to be the same
// ([nodeReads.watch]): that of a reader never changes, and that of a statement that writes only
// when it has written. The question proves nothing about a reader that is revoked: what it read
// counts only when the reader is found unrevoked after it, and the statement asks that before
// its rows leave it and at their end ([stmtLife.check]). It is asked once in 256 reads of the
// store all the same, so that a revoked statement does not go on to its end. Once a read of the
// statement has failed nothing is kept.
//
// That holds for a statement that writes too (rmp #4231). Its writes carry the command id that
// its snapshot has at that time, and a snapshot sees only what its transaction wrote under a
// lower one, so no write of the statement changes what an earlier snapshot sees. To see it, a
// read must ask with a higher command id, which [pagedStmtSource] hands out after each write;
// the ids only grow, as no transaction goes back to an earlier point of its own. The one
// snapshot whose view does change is that of [mvcc.AllOwnWrites], and at that nothing is kept.
// The nodes of a scan that began before a write therefore answer until the write, and are read
// again after it.
//
// # What is kept
//
// Private copies of the labels and the property block, of one version each: no page stays
// pinned, and every value handed out is copied from them. [exec.Project] and the scan give the
// cursors back when they are closed.

import (
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

// maxKeptNodes is the largest number of nodes a build keeps, and someKeptNodes the number for a
// build whose variables are not known.
const (
	maxKeptNodes  = 4
	someKeptNodes = 2
)

// nodeReads is the [expr.NodeResolver] of one build, with the nodes it read last.
//
// It is safe for concurrent use: [nodeReads.hold] hands the kept nodes to one reader at a time, and
// a reader that finds them taken reads for itself.
type nodeReads struct {
	ps  exec.PagedSource
	own keptNodes
	// scanned are the names whose integers need no test ([buildOpts.scannedNodes]).
	scanned map[string]struct{}
	// uses are those of the plan of the build, nil when it is not known.
	uses *nodeUses
}

// readerView is the source of a statement that only reads.
type readerView = paged.ReadView[string, float64]

// sourceWatch is what a build knows of the snapshots of its source when the source can give more
// than one, or does not hold every property that the build asks for. Most builds have none.
type sourceWatch struct {
	// clock, when not nil, counts what can make the source give another snapshot, and now is
	// the one that it gave when clock stood at nowAt. timed is that the two are set.
	clock *atomic.Uint64
	now   mvcc.Snapshot
	nowAt uint64
	timed bool
	// absentAt is the snapshot at which the names without a token were asked for last
	// (node_keys.go).
	absentAt mvcc.Snapshot
}

// watch finds out how n can tell without a question that its source would give the snapshot that
// it gave before. It can not for a source that it does not know, and then asks for each read.
func (n *nodeReads) watch() {
	switch src := n.ps.(type) {
	case *pagedStmtSource:
		n.own.watch = &sourceWatch{clock: &src.writes}
	case *treeSource:
		n.own.watch = &sourceWatch{clock: &src.uses}
	case *readerView:
		// The view of a reader. That of a transaction has a command id, which moves.
		if s := src.Snapshot(); s.CID == 0 && s.TxID == 0 {
			n.own.fixed, n.own.one.snap = true, s
		}
	}
}

// current returns the snapshot that the source would give now, or false when only the source can
// tell. The caller holds the kept nodes.
func (n *nodeReads) current() (mvcc.Snapshot, bool) {
	if n.own.fixed {
		return n.own.one.snap, true
	}
	if w := n.own.watch; w != nil && w.timed && w.nowAt == w.clock.Load() {
		return w.now, true
	}
	return mvcc.Snapshot{}, false
}

// snapshot asks the source for its snapshot. The caller holds the kept nodes of r, or r has none
// for it (own is false).
func (r pagedRead) snapshot(own bool) mvcc.Snapshot {
	r.countRead(readSnapshot)
	if !own || r.reads.own.watch == nil || r.reads.own.watch.clock == nil {
		return r.ps.PagedSnapshot()
	}
	w := r.reads.own.watch
	w.nowAt = w.clock.Load() // before the question: what is written after it counts anew
	w.now, w.timed = r.ps.PagedSnapshot(), true
	return w.now
}

// snapshotNow returns the snapshot that a reader of ps would get now, of the source only when n,
// which may be nil, does not know that it is fixed.
func (n *nodeReads) snapshotNow(ps exec.PagedSource) mvcc.Snapshot {
	if n != nil && n.own.fixed {
		if v, ok := n.ps.(*readerView); ok {
			return v.Snapshot() // not that of a place, which belongs to the holder
		}
	}
	countNodeRead(ps, readSnapshot)
	return ps.PagedSnapshot()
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

// keptNodes are the places of the kept nodes. Their holder owns them. Most plans read the nodes
// of one variable, so the others are made for the plans that need them.
type keptNodes struct {
	one    keptNode
	more   *moreNodes   // nil for one place
	sought *soughtNodes // nil until a seek hands a node on
	table  *keyTable    // the properties that the build reads (node_keys.go)
	watch  *sourceWatch // nil for a source that needs none
	free   atomic.Bool  // nobody holds the nodes; never set when nothing is kept
	places uint8        // in use, at least one
	// fixed is that the source gives one snapshot for all of its life. It is that of the
	// place one, whatever that holds. It is set once, before the first read.
	fixed bool
	// unasked counts the reads of the store since a fixed source was asked. It is asked when the
	// count comes back to 0, and then reports that its reader was revoked.
	unasked uint8
}

// moreNodes are the places after the first.
type moreNodes struct {
	nodes [maxKeptNodes - 1]keptNode
	clock uint32 // counts the uses of all places; it only chooses the place that is given up
}

// hold takes the kept nodes, or returns nil when somebody has them or nothing is kept. The caller gives
// them back with release.
func (n *nodeReads) hold() *keptNodes {
	if n.own.free.Swap(false) {
		return &n.own
	}
	return nil
}

// release gives back what [nodeReads.hold] returned.
func (ks *keptNodes) release() { ks.free.Store(true) }

// keptNode is a node and the cursor on its properties.
type keptNode struct {
	// pc is the cursor itself and not a pointer to it, which would be one object more for
	// each statement. open is that it was taken from the kernel and not given back.
	pc   kernel.PropertyCursor
	snap mvcc.Snapshot
	id   uint64
	used uint32 // when, by the clock
	open bool
	// held is that the fields describe the node id at snap: exists, and when it does pc
	// is on its properties.
	held, exists bool
}

// at returns place i, below places.
func (ks *keptNodes) at(i int) *keptNode {
	if i == 0 {
		return &ks.one
	}
	return &ks.more.nodes[i-1]
}

// find returns the place that holds node id, or nil.
func (ks *keptNodes) find(id uint64) *keptNode {
	for i := range int(ks.places) {
		if k := ks.at(i); k.held && k.id == id {
			return k
		}
	}
	return nil
}

// place returns the place for node id: the one that holds it, else one that holds nothing,
// else the one used longest ago.
func (ks *keptNodes) place(id uint64) *keptNode {
	if ks.places == 1 {
		return &ks.one
	}
	ks.more.clock++
	k := ks.find(id)
	if k == nil {
		k = &ks.one
		for i := range int(ks.places) {
			c := ks.at(i)
			if !c.held {
				k = c
				break
			}
			if c.used < k.used {
				k = c
			}
		}
	}
	k.used = ks.more.clock
	return k
}

// newNodeReads returns the node reads of a build over ps, which keep the last nodes, one for
// each place; 0 keeps none.
func newNodeReads(ps exec.PagedSource, places int) *nodeReads {
	n := &nodeReads{ps: ps}
	n.own.table = noKeys
	n.watch()
	if places > 0 {
		n.own.places = uint8(min(places, maxKeptNodes))
		if places > 1 {
			n.own.more = new(moreNodes)
		}
		n.own.free.Store(true)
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
		n = newNodeReads(pagedOf(g), bopts.keptPlaces())
		n.scanned = bopts.scannedNodes()
		if u := bopts.nodeUses(); u != noNodeUses {
			n.uses, n.own.table = u, u.table.Load()
		}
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

// ReleaseReads implements [exec.ReadReleaser]: it gives the cursors back. A later read takes
// others. A nil receiver does nothing.
func (n *nodeReads) ReleaseReads() {
	if n == nil {
		return
	}
	ks := n.hold()
	if ks == nil {
		return // nothing is kept, or a reader holds it
	}
	for i := range int(ks.places) {
		if k := ks.at(i); k.open {
			k.pc.Close()
			s := k.snap
			if !ks.fixed { // it holds on to its reader, which a tree that waits for its next use must not
				s = mvcc.Snapshot{}
			}
			*k = keptNode{snap: s}
		}
	}
	ks.sought.release()
	ks.sought = nil
	if w := ks.watch; w != nil {
		*w = sourceWatch{clock: w.clock}
	}
	ks.release()
}

// propertyCursor returns a cursor for one read of the properties of node id, and the kept
// node it belongs to or nil. The caller gives both to doneWith.
func (r pagedRead) propertyCursor(id uint64) (*kernel.PropertyCursor, *keptNode) {
	if r.reads != nil {
		if ks := r.reads.hold(); ks != nil {
			k := ks.place(id)
			k.take(r.ps)
			return &k.pc, k
		}
	}
	return r.ps.PagedKernel().PropertyCursor(), nil
}

// take makes sure that k has a cursor.
func (k *keptNode) take(ps exec.PagedSource) {
	if !k.open {
		k.pc, k.open = *ps.PagedKernel().PropertyCursor(), true
	}
}

// doneWith ends the read that propertyCursor began.
func (r pagedRead) doneWith(pc *kernel.PropertyCursor, k *keptNode) {
	if k != nil {
		r.reads.own.release()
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
	if k != nil && s.CID != mvcc.AllOwnWrites {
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
	if exists, err = r.onNode(pc, k, id); err == nil && exists {
		pc.Rewind()
	}
	return exists, err
}

// onNode is [pagedRead.nodeProperties] for a caller that does not iterate. It asks the source for
// its snapshot only when that is not known.
func (r pagedRead) onNode(pc *kernel.PropertyCursor, k *keptNode, id uint64) (exists bool, err error) {
	if k == nil {
		return r.readNode(pc, nil, id, r.snapshot(false))
	}
	own := &r.reads.own
	s, known := r.reads.current()
	if !known {
		s = r.snapshot(true)
	}
	if k.held && k.id == id && r.answers(k, id, s) || own.sought != nil && r.takeSought(k, id, s) {
		return k.exists, nil
	}
	if own.fixed {
		own.unasked++
		if own.unasked == 0 {
			s = r.snapshot(true)
		}
	}
	return r.readNode(pc, k, id, s)
}

// readNode puts pc, the cursor of k, which may be nil, on the version of node id that s sees.
func (r pagedRead) readNode(pc *kernel.PropertyCursor, k *keptNode, id uint64, s mvcc.Snapshot) (exists bool, err error) {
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
	ks := r.reads.hold()
	if ks == nil {
		return dst, false, false, nil
	}
	defer ks.release()
	k := ks.find(id)
	if k == nil && ks.sought == nil {
		return dst, false, false, nil
	}
	s, ok := r.reads.current()
	if !ok {
		s = r.snapshot(true)
	}
	if !r.answers(k, id, s) {
		if !ks.sought.has(id, s) {
			return dst, false, false, nil
		}
		k = ks.place(id)
		k.drop()
		k.take(r.ps)
		if !r.takeSought(k, id, s) {
			return dst, false, false, nil
		}
	}
	if k.exists {
		dst, err = k.pc.Labels(dst)
	}
	return dst, k.exists, true, err
}

// keptExistence reports whether node id exists when a kept node knows it.
func (r pagedRead) keptExistence(id uint64) (exists, known bool) {
	if r.reads == nil {
		return false, false
	}
	ks := r.reads.hold()
	if ks == nil {
		return false, false
	}
	defer ks.release()
	k := ks.find(id)
	if k == nil {
		return false, false
	}
	s, ok := r.reads.current()
	if !ok {
		s = r.snapshot(true)
	}
	known = r.answers(k, id, s)
	return known && k.exists, known
}

// nodeExists reports whether id names a node at the snapshot. It reads the node's slot and
// version chain only, never its body (task 3580), takes no pooled cursor when the newest
// version decides (task 3604), and calls the kernel directly: it runs once per row and
// bound node (task 3610).
func (r pagedRead) nodeExists(id uint64) (bool, error) {
	if exists, known := r.keptExistence(id); known {
		return exists, nil
	}
	r.countRead(readNodeExistence)
	ok, err := r.ps.PagedKernel().NodeExists(r.ctx, r.snapshot(false), id)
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
	// readNodeHandedOn is a read of a scan or a seek, which checked the node for its index
	// entry and handed it on.
	readNodeHandedOn
	// readNodeLabels reads only the labels of a node at the end of a relationship.
	readNodeLabels
	// readNodeRejected is a read of a scan that left the node out at once, by the filter above
	// it ([scanTest]).
	readNodeRejected
	// readKeyName asks the token store for the token of a property name.
	readKeyName
	// readSnapshot asks the source of the statement for its snapshot.
	readSnapshot
)

// nodeReadHook, when set, is told of each node read of this package's row readers. Only
// tests set it; they tell their own store by its kernel.
var nodeReadHook atomic.Pointer[func(*kernel.Kernel, nodeReadKind)]

func (r pagedRead) countRead(kind nodeReadKind) { countNodeRead(r.ps, kind) }

func countNodeRead(ps exec.PagedSource, kind nodeReadKind) {
	if h := nodeReadHook.Load(); h != nil {
		(*h)(ps.PagedKernel(), kind)
	}
}

var (
	_ expr.NodeResolver = (*nodeReads)(nil)
	_ exec.ReadReleaser = (*nodeReads)(nil)
	_ nodeseam.Taker    = (*nodeReads)(nil)
)
