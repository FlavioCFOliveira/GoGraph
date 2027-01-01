package kernel

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// ErrNoPosition reports an accessor or a positioning call on a cursor that is
// not positioned on a record.
var ErrNoPosition = fmt.Errorf("%w: cursor not positioned on a record", ErrInvalidArgument)

// NodeCursor reads nodes at a snapshot: one node by id ([NodeCursor.Single])
// or every node of an id range in ascending id order ([NodeCursor.Scan]).
// Once positioned, its accessors read the node version visible at the
// snapshot: labels and, through a [PropertyCursor], properties. These two are
// all it copies of a node, until its caller asks one node for its relationships
// ([NodeCursor.Relationships]).
//
// A NodeCursor is owned by one goroutine and is not safe for concurrent use. It may be
// re-initialised any number of times; [NodeCursor.Close] ends its use. It holds no latch or
// pin between calls; positioned data stays valid until the next Single, Scan, Next or
// Close.
//
// A closed cursor reads nothing: its positioning calls and Err fail with an error wrapping
// [ErrInvalidArgument], and a second Close does nothing. What Close gives to the next
// reader is the pooled state, never the cursor the caller holds (rmp #4079).
type NodeCursor struct{ *nodeCursor }

// closedNodeCursor is the state of every closed cursor. Nothing writes to it.
var closedNodeCursor = &nodeCursor{err: errCursorClosed}

// nodeCursor is the pooled state of a [NodeCursor].
type nodeCursor struct {
	k   *Kernel
	inv cursorInv // invariant state (gograph_invariants); empty otherwise
	//nolint:containedctx // the context of the current Single or Scan, honoured by every Next and accessor
	ctx   context.Context
	snap  mvcc.Snapshot
	vb    record.VisBuffer // the version walk and the visible version
	view  *record.NodeView // the whole visible version, in vb; nil when only its body was read
	body  record.NodeBody  // its labels, dense types and properties
	scan  idScan
	err   error
	chain []byte // chained label list of the current node, when loaded
	id    uint64

	scanning   bool
	positioned bool
	chainRead  bool
	// rels is that a caller has asked for the relationships of a node since the
	// cursor was taken: the nodes after it are read whole, so that a caller that
	// wants those of each node costs one read for each.
	rels bool
}

// reset clears the cursor for a new Single or Scan at snapshot s.
func (c *nodeCursor) reset(ctx context.Context, s mvcc.Snapshot) {
	c.scan.stop()
	c.ctx, c.snap, c.err = ctx, s, nil
	c.scanning, c.positioned, c.chainRead = false, false, false
	c.view, c.body = nil, record.NodeBody{}
}

// restart is reset for a call that reads at s; it fails, which Err then reports, for a
// closed cursor and when the reader of s has ended.
func (c *nodeCursor) restart(ctx context.Context, s mvcc.Snapshot) error {
	if c.k == nil {
		return errCursorClosed
	}
	c.reset(ctx, s)
	if s.Ended() {
		c.err = graph.ErrViewClosed
	}
	return c.err
}

// Single positions the cursor on node id as snapshot s sees it and reports
// whether the node exists at s. An id outside the node id space does not
// exist. A later Next returns false. Single waits only on latches and page
// I/O, honouring ctx; errors are the record stores' (corruption, I/O, ctx).
func (c *nodeCursor) Single(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("NodeCursor.Single")
	if err := c.restart(ctx, s); err != nil {
		return false, err
	}
	c.inv.set(stateExhausted)
	if _, _, ok := record.NodeLocation(id); !ok {
		return false, nil
	}
	found, err := c.load(id)
	if err != nil {
		c.err = err
		return false, err
	}
	c.inv.set(stepState(found))
	return found, nil
}

// Exists reports whether node id exists at snapshot s, as [NodeCursor.Single]
// would report it, without positioning the cursor: it reads only the node's
// slot and walks its version chain ([record.Visibility.NodeExists]), never the
// node body, so it costs one node-page access instead of the slot, the body's
// dynamic run and a second slot copy. An id outside the node id space does not
// exist. After Exists the cursor is not positioned and a later Next returns
// false. Exists waits only on latches and page I/O, honouring ctx; errors are
// the record stores' (slot or undo corruption, I/O, ctx). A corrupt body of an
// existing node is not detected here but by its first label or property read.
func (c *nodeCursor) Exists(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("NodeCursor.Exists")
	if err := c.restart(ctx, s); err != nil {
		return false, err
	}
	c.inv.set(stateExhausted)
	if _, _, ok := record.NodeLocation(id); !ok {
		return false, nil
	}
	found, err := c.k.vis.NodeExists(ctx, id, s, &c.vb)
	if err != nil {
		c.err = err
		return false, err
	}
	return found, nil
}

// NodeExists reports whether node id exists at snapshot s, exactly as
// [NodeCursor.Exists] reports it, without taking a cursor from the pool: it
// copies the node's slot into a stack buffer and decides from the newest
// version's header when that version is free or visible to s
// ([record.Visibility.NodeExistsNewest]), the case of every committed node a
// reader sees. Otherwise — the newest version is invisible to s, so the
// version chain must be walked — it takes a pooled cursor and asks
// [NodeCursor.Exists], which reads the slot again. An id outside the node id
// space does not exist. It is safe for concurrent use and allocates nothing;
// it waits only on latches and page I/O, honouring ctx; errors are those of
// NodeCursor.Exists.
func (k *Kernel) NodeExists(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	if s.Ended() {
		return false, graph.ErrViewClosed
	}
	if _, _, ok := record.NodeLocation(id); !ok {
		return false, nil
	}
	var w [record.NodeSlotWords]uint64
	exists, decided, err := k.vis.NodeExistsNewest(ctx, id, s, &w)
	if err != nil || decided {
		return exists, err
	}
	c := k.NodeCursor()
	defer c.Close()
	return c.Exists(ctx, s, id)
}

// ExistsWithLabel reports whether node id exists at snapshot s, as
// [NodeCursor.Single] would report it, and whether that version carries
// label, as [NodeCursor.HasLabel] would report it after Single: one slot read
// serves both. It reads the slot, walks its version chain and reads the label
// section of the visible version only ([record.Visibility.NodeLabels]): from
// the slot for an inline body, else the label prefix of the body's dynamic
// run, never the properties or adjacency. A chained label list is read through
// the chain store. An id outside the node id space does not exist. After
// ExistsWithLabel the cursor is not positioned and a later Next returns false.
// It waits only on latches and page I/O, honouring ctx; errors are the record
// stores' (slot, label-section, chain or undo corruption, I/O, ctx). A corrupt
// later body section of an existing node is not detected here but by its
// first property or adjacency read.
func (c *nodeCursor) ExistsWithLabel(ctx context.Context, s mvcc.Snapshot, id uint64, label uint32) (exists, has bool, err error) {
	c.inv.live("NodeCursor.ExistsWithLabel")
	if err := c.restart(ctx, s); err != nil {
		return false, false, err
	}
	c.inv.set(stateExhausted)
	if _, _, ok := record.NodeLocation(id); !ok {
		return false, false, nil
	}
	labels, found, err := c.k.vis.NodeLabels(ctx, id, s, &c.vb)
	if err != nil {
		c.err = err
		return false, false, err
	}
	if !found {
		return false, false, nil
	}
	has, chained := labels.Has(label)
	if !chained {
		return true, has, nil
	}
	ref, _ := labels.Chain()
	b, err := c.k.labelChain(ctx, ref, id, labels.Count(), c.chain[:0])
	c.chain = b
	if err != nil {
		c.err = err
		return false, false, err
	}
	for i := 0; i < len(b); i += 4 {
		if binary.LittleEndian.Uint32(b[i:]) == label {
			return true, true, nil
		}
	}
	return true, false, nil
}

// Scan starts an iteration over the nodes with ids in [from, to) that exist
// at snapshot s, in ascending id order; to = 0 means no upper bound. Ids are
// bounded by the node allocator's high-water when Scan is called. The id
// range supports morsel partitioning: disjoint ranges may be scanned by
// distinct cursors concurrently. Errors surface through Next and Err.
func (c *nodeCursor) Scan(ctx context.Context, s mvcc.Snapshot, from, to uint64) {
	c.inv.live("NodeCursor.Scan")
	if c.restart(ctx, s) != nil {
		return // reported by Err
	}
	c.inv.set(stateInitial)
	if err := c.scan.start(c.k, pagefile.FileKindNodes, from, to, c.k.nodeIDs.HighWater()); err != nil {
		c.err = err
		c.inv.set(stateExhausted)
		return
	}
	c.scanning = true
}

// Next advances a scan to the next node that exists at the snapshot and
// reports whether there is one. It returns false at the end of the range, on
// an error (see Err), and after Single. It allocates nothing when the pages
// are cached.
func (c *nodeCursor) Next() bool {
	c.inv.live("NodeCursor.Next")
	if c.inv.exhausted() || c.k == nil {
		return false
	}
	c.positioned = false
	if !c.scanning || c.err != nil {
		c.inv.set(stateExhausted)
		return false
	}
	for {
		if c.snap.Ended() {
			return c.fail(graph.ErrViewClosed)
		}
		id, ok, err := c.scan.step(c.ctx)
		if err != nil {
			return c.fail(err)
		}
		if !ok {
			c.scanning = false
			c.inv.set(stateExhausted)
			return false
		}
		found, err := c.load(id)
		if err != nil {
			return c.fail(err)
		}
		if found {
			c.inv.set(statePositioned)
			return true
		}
	}
}

// fail ends the iteration with err.
func (c *nodeCursor) fail(err error) bool {
	c.inv.set(stateExhausted)
	c.err, c.scanning, c.positioned = err, false, false
	c.scan.stop()
	return false
}

// load reads the version of node id visible to the cursor's snapshot and
// positions the cursor on it when it exists. The newest version is read
// through the scan's ring while a scan runs (nil for Single: the default
// strategy); the version walk reads undo records and older bodies through
// the default strategy. The relationships of the version are read, when somebody
// asks, and validated by [NodeCursor.Relationships], not here.
//
// The version is read whole when the relationships are likely to be wanted, and
// when the snapshot sees every write of its own transaction: a second read could
// then find another version.
func (c *nodeCursor) load(id uint64) (bool, error) {
	c.positioned, c.chainRead, c.view = false, false, nil
	if !c.rels && (c.snap.TxID == 0 || c.snap.CID != mvcc.AllOwnWrites) {
		body, ok, err := c.k.vis.NodePropsVia(c.ctx, c.scan.ring, id, c.snap, &c.vb)
		if err != nil || !ok {
			return false, err
		}
		c.id, c.body, c.positioned = id, *body, true
		return true, nil
	}
	view, ok, err := c.k.vis.NodeVia(c.ctx, c.scan.ring, id, c.snap, &c.vb)
	if err != nil || !ok {
		return false, err
	}
	body, err := view.ParseProps(c.k.entryBytes)
	if err != nil {
		return false, err
	}
	c.id, c.view, c.body, c.positioned = id, view, body, true
	return true, nil
}

// Err returns the error that ended the last Single or iteration, or nil.
func (c *nodeCursor) Err() error {
	c.inv.live("NodeCursor.Err")
	return c.err
}

// ID returns the id of the current node.
func (c *nodeCursor) ID() uint64 {
	c.inv.access("NodeCursor.ID")
	return c.id
}

// LabelCount returns the number of labels of the current node.
func (c *nodeCursor) LabelCount() int {
	c.inv.access("NodeCursor.LabelCount")
	return c.body.LabelCount()
}

// HasLabel reports whether the current node carries label. An inline label
// list is binary-searched; a chained list is read once per position.
func (c *nodeCursor) HasLabel(label uint32) (bool, error) {
	c.inv.live("NodeCursor.HasLabel")
	if !c.positioned {
		return false, ErrNoPosition
	}
	has, chained := c.body.HasLabel(label)
	if !chained {
		return has, nil
	}
	ids, err := c.chainedLabels()
	if err != nil {
		return false, err
	}
	for i := 0; i < len(ids); i += 4 {
		if binary.LittleEndian.Uint32(ids[i:]) == label {
			return true, nil
		}
	}
	return false, nil
}

// Labels appends the labels of the current node to dst, in ascending id
// order, and returns the extended slice.
func (c *nodeCursor) Labels(dst []uint32) ([]uint32, error) {
	c.inv.live("NodeCursor.Labels")
	if !c.positioned {
		return dst, ErrNoPosition
	}
	if _, chained := c.body.LabelChain(); !chained {
		return c.body.AppendLabels(dst), nil
	}
	ids, err := c.chainedLabels()
	if err != nil {
		return dst, err
	}
	for i := 0; i < len(ids); i += 4 {
		dst = append(dst, binary.LittleEndian.Uint32(ids[i:]))
	}
	return dst, nil
}

// chainedLabels returns the chained label list of the current node as
// little-endian u32 ids, reading the chain on first use at this position.
func (c *nodeCursor) chainedLabels() ([]byte, error) {
	if c.chainRead {
		return c.chain, nil
	}
	if c.snap.Ended() {
		return nil, graph.ErrViewClosed // nothing keeps the chain any more
	}
	ref, _ := c.body.LabelChain()
	b, err := c.k.labelChain(c.ctx, ref, c.id, c.body.LabelCount(), c.chain[:0])
	c.chain = b
	if err != nil {
		return nil, err
	}
	c.chainRead = true
	return b, nil
}

// labelChain reads the chained label list ref of node id, which holds count labels, into
// buf and returns it as little-endian u32 ids. The buffer is returned with an error too.
func (k *Kernel) labelChain(ctx context.Context, ref record.ChainRef, id uint64, count int, buf []byte) ([]byte, error) {
	b, err := k.chains.ReadChain(ctx, ref, id, buf)
	if err == nil && (len(b)%4 != 0 || len(b)/4 != count) {
		err = fmt.Errorf("%w: chained label list of node %d does not match its label count", record.ErrCorrupt, id)
	}
	return b, err
}

// PropBlock returns the property block of the current node version (§8.4) without copying it,
// or false when the version keeps it in a chain, which only [NodeCursor.Properties] reads, and
// when the cursor is not positioned. The bytes are valid until the cursor moves.
func (c *nodeCursor) PropBlock() ([]byte, bool) {
	c.inv.live("NodeCursor.PropBlock")
	if !c.positioned {
		return nil, false
	}
	_, chained := c.body.PropsChain()
	return c.body.PropBlock(), !chained
}

// Properties positions pc on the properties of the current node version.
// pc copies the property block (or reads a chained one), so it stays valid
// after this cursor moves.
func (c *nodeCursor) Properties(pc *PropertyCursor) error {
	c.inv.live("NodeCursor.Properties")
	if !c.positioned {
		return ErrNoPosition
	}
	return pc.fromNode(c.ctx, c.snap, c.id, &c.body, false)
}

// Relationships starts tc on the relationships of the current node, as
// [RelTraversalCursor.Init] at the snapshot of this cursor does, from the version this cursor
// stands on. The first call reads the relationships of that version, which the cursor has not
// copied ([record.Visibility.NodeAdjacencyAgain]); from the next Single or Next on, the cursor
// reads each node whole and this call reads nothing. tc may read the version in place, so its
// iteration must end before this cursor moves or is closed. Errors surface through tc's Next
// and Err, a revoked snapshot (mvcc.ErrSnapshotTooOld) included.
func (c *nodeCursor) Relationships(tc *RelTraversalCursor, dir record.Direction, types []uint32) error {
	c.inv.live("NodeCursor.Relationships")
	if !c.positioned {
		return ErrNoPosition
	}
	tc.inv.live("RelTraversalCursor.Init")
	tc.inv.set(stateInitial)
	c.rels = true
	if !tc.begin(c.ctx, c.snap, c.id, dir, false, 0) {
		return nil
	}
	if c.view == nil {
		body, err := c.k.vis.NodeAdjacencyAgain(c.ctx, c.id, c.snap, &tc.nodeVB, types)
		if tc.err = err; err == nil {
			tc.plan(body, types)
		}
		return nil
	}
	body, err := c.view.Parse(c.k.entryBytes)
	if tc.err = err; err == nil {
		tc.plan(&body, types)
	}
	return nil
}

// Close ends any iteration and returns its state to the kernel's pool. Close is idempotent
// (under the gograph_invariants tag a second Close panics instead, and the state is not
// recycled: invariants.go).
func (h *NodeCursor) Close() {
	c := h.nodeCursor
	if c == nil || c == closedNodeCursor {
		return
	}
	c.inv.close("NodeCursor.Close")
	c.reset(context.Background(), mvcc.Snapshot{})
	c.ctx, c.rels = nil, false
	c.chain = trimBuf(c.chain, 1)
	if !invariantsEnabled {
		h.nodeCursor = closedNodeCursor
		c.k.nodePool.Put(c)
	}
}
