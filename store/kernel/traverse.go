package kernel

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// travMode is the iteration plan of a [RelTraversalCursor].
type travMode uint8

const (
	travDone  travMode = iota // nothing (left) to emit
	travTyped                 // one type at a time, from c.types
	travMerge                 // inline groups merged with the whole dense sub-tree
)

// travSource is the source the current type is read from.
type travSource uint8

const (
	srcNone   travSource = iota
	srcInline            // an inline adjacency group
	srcDense             // a dense sub-tree range
)

// RelTraversalCursor iterates the relationships of one node, as the node
// version visible at the cursor's snapshot holds them, for a traversal
// direction and a set of relationship types: ExpandAll ([RelTraversalCursor.Init])
// or, restricted to one neighbour, ExpandInto ([RelTraversalCursor.InitInto]).
//
// It merges the node's inline adjacency groups and its dense sub-tree into
// one order: type ascending, then direction segment (OUT then LOOP for
// record.Outgoing, LOOP then IN for record.Incoming, OUT, LOOP, IN for
// record.Both, so a self-loop is returned once per traversal), then
// neighbour id, then relationship id. Each entry carries the relationship
// id, the neighbour and, under the D18 option, the weight copy, so a
// traversal reads no relationship record unless properties are requested
// (D6b; [RelTraversalCursor.Properties]).
//
// A RelTraversalCursor is owned by one goroutine and is not safe for concurrent use. It may
// be re-initialised any number of times, which is the allocation-free way to expand row
// after row; [RelTraversalCursor.Close] ends its use. It holds no latch or pin between
// calls; positioned data stays valid until the next Init, InitInto, Next or Close.
// An iteration that [NodeCursor.Relationships] started also ends with the position of that
// cursor.
//
// A closed cursor reads nothing: its positioning calls and Err fail with an error wrapping
// [ErrInvalidArgument], and a second Close does nothing. What Close gives to the next
// reader is the pooled state, never the cursor the caller holds (rmp #4079).
type RelTraversalCursor struct{ *relTraversal }

// closedRelTraversalCursor is the state of every closed cursor. Nothing writes to it.
var closedRelTraversalCursor = &relTraversal{err: errCursorClosed}

// relTraversal is the pooled state of a [RelTraversalCursor].
type relTraversal struct {
	k   *Kernel
	inv cursorInv // invariant state (gograph_invariants); empty otherwise
	//nolint:containedctx // the context of the current Init, honoured by every Next
	ctx  context.Context
	snap mvcc.Snapshot

	// nodeVB holds the visible node version the body aliases; denseVB
	// resolves dense entries. They are distinct because an older node
	// version's body aliases the undo image of its buffer.
	nodeVB  record.VisBuffer
	denseVB record.VisBuffer
	body    record.NodeBody
	adj     record.AdjBlock

	types  []uint32          // travTyped: sorted distinct types
	groups []record.AdjGroup // travMerge: inline groups in type order

	dc   record.DenseCursor
	g    record.AdjGroup
	peek record.DenseEntry // travMerge: next visible dense entry
	err  error

	node, nbr uint64
	ti, gi    int
	si        int // index into dirs of the current segment
	pos, end  int // current inline segment range

	curNbr, curRel, curWeight uint64
	curType                   uint32

	dir      record.Direction
	dirs     [3]record.Dir
	ndirs    int
	curDir   record.Dir
	mode     travMode
	src      travSource
	into     bool
	dcOpen   bool
	hasPeek  bool
	position bool
}

// newRelTraversal returns the state of a traversal cursor of k with pre-sized
// scratch.
func newRelTraversal(k *Kernel) *relTraversal {
	return &relTraversal{
		k:      k,
		types:  make([]uint32, 0, typeScratch),
		groups: make([]record.AdjGroup, 0, typeScratch),
	}
}

// directionSegments stores in dst the direction codes traversal direction d
// reads, in emission order, and returns their number; false for an unknown
// direction.
func directionSegments(d record.Direction, dst *[3]record.Dir) (int, bool) {
	switch d {
	case record.Outgoing:
		dst[0], dst[1] = record.DirOut, record.DirLoop
		return 2, true
	case record.Incoming:
		dst[0], dst[1] = record.DirLoop, record.DirIn
		return 2, true
	case record.Both:
		*dst = [3]record.Dir{record.DirOut, record.DirLoop, record.DirIn}
		return 3, true
	}
	return 0, false
}

// Init starts an iteration over the relationships of node, as snapshot s
// sees it, for traversal direction dir and the relationship types in types;
// an empty types means every type. types may be unsorted and hold
// duplicates; it is copied. A node that does not exist at s has no
// relationships. Errors surface through Next and Err.
func (c *relTraversal) Init(ctx context.Context, s mvcc.Snapshot, node uint64, dir record.Direction, types []uint32) {
	c.inv.live("RelTraversalCursor.Init")
	c.inv.set(stateInitial)
	c.start(ctx, s, node, dir, types, false, 0)
}

// InitInto is Init restricted to the relationships whose other endpoint is
// nbr (ExpandInto): for each type, the parallel relationships to nbr are one
// binary search in an inline segment or one key range of the dense sub-tree
// (§12.10). With nbr equal to node it returns the node's self-loops.
func (c *relTraversal) InitInto(ctx context.Context, s mvcc.Snapshot, node uint64, dir record.Direction, types []uint32, nbr uint64) {
	c.inv.live("RelTraversalCursor.InitInto")
	c.inv.set(stateInitial)
	c.start(ctx, s, node, dir, types, true, nbr)
}

// reset clears the iteration state.
func (c *relTraversal) reset(ctx context.Context, s mvcc.Snapshot) {
	c.closeDense()
	c.ctx, c.snap, c.err = ctx, s, nil
	c.body, c.adj, c.g = record.NodeBody{}, record.AdjBlock{}, record.AdjGroup{}
	clear(c.groups)
	c.types, c.groups = c.types[:0], c.groups[:0]
	c.ti, c.gi, c.si, c.pos, c.end = 0, 0, 0, 0, 0
	c.mode, c.src = travDone, srcNone
	c.hasPeek, c.position, c.into = false, false, false
}

// begin prepares an iteration of node and reports whether its version is wanted.
func (c *relTraversal) begin(ctx context.Context, s mvcc.Snapshot, node uint64, dir record.Direction, into bool, nbr uint64) bool {
	if c.k == nil {
		return false // closed: reported by Err
	}
	c.reset(ctx, s)
	if s.Ended() {
		c.err = graph.ErrViewClosed
		return false
	}
	n, ok := directionSegments(dir, &c.dirs)
	if !ok {
		c.err = fmt.Errorf("%w: traversal direction %d", ErrInvalidArgument, dir)
		return false
	}
	c.ndirs, c.dir, c.node, c.into, c.nbr = n, dir, node, into, nbr
	_, _, ok = record.NodeLocation(node)
	return ok
}

// start is Init and InitInto.
func (c *relTraversal) start(ctx context.Context, s mvcc.Snapshot, node uint64, dir record.Direction, types []uint32, into bool, nbr uint64) {
	if !c.begin(ctx, s, node, dir, into, nbr) {
		return
	}
	view, found, err := c.k.vis.Node(ctx, node, s, &c.nodeVB)
	if err != nil {
		c.err = err
		return
	}
	if !found {
		return
	}
	body, err := view.Parse(c.k.entryBytes)
	if err != nil {
		c.err = err
		return
	}
	c.plan(&body, types)
}

// plan sets the iteration over body, the visible version of the node, after begin.
func (c *relTraversal) plan(body *record.NodeBody, types []uint32) {
	c.body = *body
	c.adj = c.body.Adjacency()

	switch {
	case len(types) > 0:
		c.types = append(c.types, types...)
		slices.Sort(c.types)
		c.types = slices.Compact(c.types)
		c.mode = travTyped
	case c.into && !c.body.DenseAll():
		// Untyped ExpandInto: every type the node holds, inline or listed
		// dense (two disjoint sets), each probed for nbr.
		for g := range c.adj.Groups() {
			c.types = append(c.types, g.Type())
		}
		for i := range c.body.DenseTypeCount() {
			c.types = append(c.types, c.body.DenseType(i))
		}
		slices.Sort(c.types)
		c.mode = travTyped
	default:
		for g := range c.adj.Groups() {
			c.groups = append(c.groups, g)
		}
		c.mode = travMerge
		if c.body.DenseAll() || c.body.DenseTypeCount() > 0 {
			c.closeDense()
			c.dc, c.dcOpen = c.k.dense.SeekAll(c.ctx, c.node, c.dir), true
		}
	}
}

// Next advances to the next relationship and reports whether there is one.
// It returns false at the end and on an error (see Err). It allocates nothing
// when the pages are cached.
func (c *relTraversal) Next() bool {
	c.inv.live("RelTraversalCursor.Next")
	if c.inv.exhausted() || c.k == nil {
		return false
	}
	c.position = false
	if c.err == nil && c.snap.Ended() {
		c.err = graph.ErrViewClosed
	}
	if c.err != nil {
		c.inv.set(stateExhausted)
		return false
	}
	var ok bool
	switch c.mode {
	case travTyped:
		ok = c.nextTyped()
	case travMerge:
		ok = c.nextMerge()
	}
	if !ok {
		c.mode = travDone
		c.closeDense()
	}
	c.position = ok
	c.inv.set(stepState(ok))
	return ok
}

// nextTyped emits the entries of c.types, one type after the other.
func (c *relTraversal) nextTyped() bool {
	for {
		switch c.src {
		case srcInline:
			if c.nextInline() {
				return true
			}
		case srcDense:
			if c.nextDenseTyped() {
				return true
			}
			if c.err != nil {
				return false
			}
		}
		c.src = srcNone
		if c.ti >= len(c.types) {
			return false
		}
		t := c.types[c.ti]
		c.ti++
		if g, ok := c.adj.Group(t); ok {
			c.startInline(g)
			continue
		}
		if c.body.IsDenseType(t) {
			c.startDense(t)
		}
	}
}

// nextMerge emits the inline groups merged, by type, with the dense entries
// of the types dense at the snapshot. The two streams are type-sorted and
// hold disjoint types.
func (c *relTraversal) nextMerge() bool {
	for {
		if c.src == srcInline {
			if c.nextInline() {
				return true
			}
			c.src = srcNone
		}
		if c.dcOpen && !c.hasPeek && !c.fillPeek() && c.err != nil {
			return false
		}
		if c.gi < len(c.groups) && (!c.hasPeek || c.groups[c.gi].Type() < c.peek.Key.Type) {
			c.startInline(c.groups[c.gi])
			c.gi++
			continue
		}
		if !c.hasPeek {
			return false
		}
		c.hasPeek = false
		c.setDense(&c.peek)
		return true
	}
}

// startInline begins the segments of inline group g.
func (c *relTraversal) startInline(g record.AdjGroup) {
	c.g, c.si, c.src = g, 0, srcInline
	c.pos, c.end = c.segment(c.dirs[0])
}

// segment returns the index range of segment d of the current group the
// traversal reads: all of it, or the entries naming nbr for ExpandInto.
func (c *relTraversal) segment(d record.Dir) (lo, hi int) {
	if c.into {
		return c.g.Find(d, c.nbr)
	}
	return 0, c.g.Len(d)
}

// nextInline emits the next entry of the current inline group.
func (c *relTraversal) nextInline() bool {
	for {
		if c.pos < c.end {
			d := c.dirs[c.si]
			e := c.g.Entry(d, c.pos)
			c.pos++
			c.curType, c.curDir, c.curNbr, c.curRel, c.curWeight = c.g.Type(), d, e.Nbr, e.RelID, e.Weight
			return true
		}
		c.si++
		if c.si >= c.ndirs {
			return false
		}
		c.pos, c.end = c.segment(c.dirs[c.si])
	}
}

// startDense begins the dense entries of type t: one range for ExpandAll,
// one neighbour range per direction code for ExpandInto.
func (c *relTraversal) startDense(t uint32) {
	c.curType, c.si, c.src = t, 0, srcDense
	if c.into {
		c.closeDense()
		c.dc, c.dcOpen = c.k.dense.SeekNbr(c.ctx, c.node, t, c.dirs[0], c.nbr), true
		return
	}
	c.closeDense()
	c.dc, c.dcOpen = c.k.dense.Seek(c.ctx, c.node, t, c.dir), true
}

// nextDenseTyped emits the next visible dense entry of the current type.
func (c *relTraversal) nextDenseTyped() bool {
	for {
		for c.dc.Next() {
			e := c.dc.Entry()
			ok, err := c.resolve(&e)
			if err != nil {
				c.err = err
				return false
			}
			if ok {
				c.setDense(&e)
				return true
			}
		}
		if err := c.dc.Err(); err != nil {
			c.err = err
			return false
		}
		c.closeDense()
		if !c.into {
			return false
		}
		c.si++
		if c.si >= c.ndirs {
			return false
		}
		c.closeDense()
		c.dc, c.dcOpen = c.k.dense.SeekNbr(c.ctx, c.node, c.curType, c.dirs[c.si], c.nbr), true
	}
}

// fillPeek reads the next dense entry of the merge — of a type dense at the
// snapshot, naming nbr for ExpandInto, and visible — into c.peek. It reports
// whether there is one; at the end or on an error (c.err) it closes the
// dense cursor.
func (c *relTraversal) fillPeek() bool {
	for c.dc.Next() {
		e := c.dc.Entry()
		if !c.denseAt(e.Key.Type) || (c.into && e.Key.Nbr != c.nbr) {
			continue
		}
		ok, err := c.resolve(&e)
		if err != nil {
			c.err = err
			c.closeDense()
			return false
		}
		if ok {
			c.peek, c.hasPeek = e, true
			return true
		}
	}
	if err := c.dc.Err(); err != nil {
		c.err = err
	}
	c.closeDense()
	return false
}

// denseAt reports whether type t is read from the dense tree at the
// snapshot: the visible node version holds no inline group of t and lists it
// dense (or is DENSE_ALL). A sub-tree entry of any other type belongs to a
// version the snapshot does not see as dense (a later sparse → dense move).
func (c *relTraversal) denseAt(t uint32) bool {
	if len(c.groups) > 0 {
		if _, found := slices.BinarySearchFunc(c.groups, t, func(g record.AdjGroup, t uint32) int {
			return cmp.Compare(g.Type(), t)
		}); found {
			return false
		}
	}
	return c.body.IsDenseType(t)
}

// resolve replaces *e, the newest version of a dense entry, with the version
// visible at the snapshot and reports whether the entry exists there.
func (c *relTraversal) resolve(e *record.DenseEntry) (bool, error) {
	v, ok, err := c.k.vis.DenseVersion(c.ctx, c.node, *e, c.snap, &c.denseVB)
	if err != nil || !ok {
		return false, err
	}
	*e = v
	return true, nil
}

// setDense makes dense entry e the current relationship.
func (c *relTraversal) setDense(e *record.DenseEntry) {
	c.curType, c.curDir, c.curNbr, c.curRel, c.curWeight = e.Key.Type, e.Key.Dir, e.Key.Nbr, e.Key.RelID, e.Weight
}

// closeDense closes the current dense cursor, if any.
func (c *relTraversal) closeDense() {
	if c.dcOpen {
		c.dc.Close()
		c.dc, c.dcOpen = record.DenseCursor{}, false
	}
}

// Err returns the error that ended the last iteration, or nil.
func (c *relTraversal) Err() error {
	c.inv.live("RelTraversalCursor.Err")
	return c.err
}

// Node returns the node the traversal started from.
func (c *relTraversal) Node() uint64 {
	c.inv.live("RelTraversalCursor.Node")
	return c.node
}

// RelID returns the id of the current relationship.
func (c *relTraversal) RelID() uint64 {
	c.inv.access("RelTraversalCursor.RelID")
	return c.curRel
}

// Type returns the type token id of the current relationship.
func (c *relTraversal) Type() uint32 {
	c.inv.access("RelTraversalCursor.Type")
	return c.curType
}

// Dir returns the direction code of the current relationship relative to the
// traversal's node: record.DirOut (the node is the source), record.DirIn (the
// node is the target) or record.DirLoop (both).
func (c *relTraversal) Dir() record.Dir {
	c.inv.access("RelTraversalCursor.Dir")
	return c.curDir
}

// Other returns the other endpoint of the current relationship; the
// traversal's node for a self-loop.
func (c *relTraversal) Other() uint64 {
	c.inv.access("RelTraversalCursor.Other")
	return c.curNbr
}

// Source returns the source node of the current relationship.
func (c *relTraversal) Source() uint64 {
	c.inv.access("RelTraversalCursor.Source")
	if c.curDir == record.DirIn {
		return c.curNbr
	}
	return c.node
}

// Target returns the target node of the current relationship.
func (c *relTraversal) Target() uint64 {
	c.inv.access("RelTraversalCursor.Target")
	if c.curDir == record.DirOut {
		return c.curNbr
	}
	return c.node
}

// Weight returns the weight copy word of the current relationship (its
// fixed-width encoding zero-padded to 8 bytes, little-endian; D18) and true,
// or false when the store keeps weights only in the relationship record, which
// [RelCursor.Weight] then reads.
func (c *relTraversal) Weight() (uint64, bool) {
	c.inv.access("RelTraversalCursor.Weight")
	if c.k == nil || !c.k.weightCopy {
		return 0, false
	}
	return c.curWeight, true
}

// Properties positions pc on the properties of the current relationship as
// the traversal's snapshot sees it: the one step of a traversal that reads
// the relationship record (D6b). A relationship absent at the snapshot while
// an adjacency entry the snapshot sees names it is corruption.
func (c *relTraversal) Properties(pc *PropertyCursor) error {
	c.inv.live("RelTraversalCursor.Properties")
	if !c.position {
		return ErrNoPosition
	}
	found, err := pc.InitRel(c.ctx, c.snap, c.curRel)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: adjacency entry of node %d names relationship %d, absent at the snapshot",
			record.ErrCorrupt, c.node, c.curRel)
	}
	return nil
}

// Close ends any iteration and returns its state to the kernel's pool. Close is idempotent
// (under the gograph_invariants tag a second Close panics instead, and the state is not
// recycled: invariants.go).
func (h *RelTraversalCursor) Close() {
	c := h.relTraversal
	if c == nil || c == closedRelTraversalCursor {
		return
	}
	c.inv.close("RelTraversalCursor.Close")
	c.reset(context.Background(), mvcc.Snapshot{})
	c.ctx = nil
	c.types = trimBuf(c.types, 4)
	c.groups = trimBuf(c.groups, 48)
	if !invariantsEnabled {
		h.relTraversal = closedRelTraversalCursor
		c.k.travPool.Put(c)
	}
}
