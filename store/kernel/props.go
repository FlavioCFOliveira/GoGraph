package kernel

import (
	"context"
	"encoding/binary"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PropertyCursor reads the properties of one node or relationship version
// (§8.4 property block), in ascending property-key order ([PropertyCursor.Next])
// or by key ([PropertyCursor.Find]). It is positioned from a [NodeCursor],
// [RelCursor] or [RelTraversalCursor] (their Properties methods), or directly
// with [PropertyCursor.InitNode] and [PropertyCursor.InitRel].
//
// The cursor holds its own copy of the property block, or the version it read
// itself, so it stays valid after the cursor it was positioned from moves. Inline values are read
// without allocating ([PropertyCursor.Int64], [PropertyCursor.Text], …);
// [PropertyCursor.Value] builds the value, reading an out-of-line one from
// its overflow chain.
//
// A PropertyCursor is owned by one goroutine and is not safe for concurrent use. It may be
// re-positioned any number of times; [PropertyCursor.Close] ends its use.
//
// A closed cursor reads nothing: its positioning calls and Err fail with an error wrapping
// [ErrInvalidArgument], and a second Close does nothing. What Close gives to the next
// reader is the pooled state, never the cursor the caller holds (rmp #4079).
type PropertyCursor struct{ *propertyCursor }

// closedPropertyCursor is the state of every closed cursor. Nothing writes to it.
var closedPropertyCursor = &propertyCursor{err: errCursorClosed}

// propertyCursor is the pooled state of a [PropertyCursor].
type propertyCursor struct {
	k   *Kernel
	inv cursorInv // invariant state (gograph_invariants); empty otherwise
	//nolint:containedctx // the context of the current positioning, used to read out-of-line values
	ctx   context.Context
	snap  mvcc.Snapshot // the version was read at it; an out-of-line value is read under it too
	vb    record.VisBuffer
	own   []byte // the cursor's copy of a block
	block []byte // the block: own, or the version InitNode or InitRel read into vb
	it    record.PropIter
	ent   record.PropEntry
	err   error
	owner uint64
	at    readseam.PropPlace // where Find stopped in block
	// labels are those of the node InitNode read, in vb; hasLabels is that there are any
	// to ask for. chain holds a chained list once it was read (chainRead).
	labels    record.NodeLabels
	chain     []byte
	hasLabels bool
	chainRead bool
	// copied are the labels in the place of labels, when the cursor took the version from
	// another reader (adopt) and isCopy is set.
	copied []uint32
	isCopy bool

	ready      bool // a block is loaded
	positioned bool // ent is an entry of the block
}

// reset clears the cursor for a new positioning.
func (c *propertyCursor) reset(ctx context.Context, s mvcc.Snapshot) {
	if invariantsEnabled {
		poison(c.block) // Text bytes are valid only until re-positioning
		c.inv.set(stateInitial)
	}
	c.ctx, c.snap, c.err = ctx, s, nil
	c.ready, c.positioned = false, false
	c.labels, c.hasLabels, c.chainRead, c.isCopy = record.NodeLabels{}, false, false, false
	c.ent = record.PropEntry{}
	c.it = record.NewPropIter(nil)
	c.at = readseam.PropPlace{}
}

// restart is reset for a call that reads at s ([nodeCursor.restart]).
func (c *propertyCursor) restart(ctx context.Context, s mvcc.Snapshot) error {
	if c.k == nil {
		return errCursorClosed
	}
	c.reset(ctx, s)
	if s.Ended() {
		c.err = graph.ErrViewClosed
	}
	return c.err
}

// load makes block, owned by record owner, the cursor's block.
func (c *propertyCursor) load(owner uint64) {
	c.owner, c.ready = owner, true
	c.it = record.NewPropIter(c.block)
}

// keep makes block, not in a chain, the cursor's block. It is copied unless it is
// held in c.vb, which nothing changes before the next positioning. A build with
// invariants copies it always, because reset overwrites what the cursor lent, and
// c.vb may remember a version for the next read.
func (c *propertyCursor) keep(block []byte, held bool) {
	if held && !invariantsEnabled {
		c.block = block
		return
	}
	c.own = append(c.own[:0], block...)
	c.block = c.own
}

// fromNode positions the cursor on the property block of body, the body of the
// version of node id that s sees; held reports that body is in c.vb.
func (c *propertyCursor) fromNode(ctx context.Context, s mvcc.Snapshot, id uint64, body *record.NodeBody, held bool) error {
	if err := c.restart(ctx, s); err != nil {
		return err
	}
	if ref, chained := body.PropsChain(); chained {
		b, err := c.k.chains.ReadChain(ctx, ref, id, c.own[:0])
		c.own, c.block = b, b
		if err != nil {
			c.err = err
			return err
		}
	} else {
		c.keep(body.PropBlock(), held)
	}
	c.load(id)
	return nil
}

// fromRel positions the cursor on the property block of the relationship
// version rec, which s sees; held reports that rec is in c.vb.
func (c *propertyCursor) fromRel(ctx context.Context, s mvcc.Snapshot, rec *record.RelRecord, held bool) error {
	if err := c.restart(ctx, s); err != nil {
		return err
	}
	if rec.PropsChain.Ptr.IsNull() {
		c.keep(rec.Props, held)
	} else {
		b, err := rec.PropBlock(ctx, c.k.chains, c.own[:0])
		c.own, c.block = b, b
		if err != nil {
			c.err = err
			return err
		}
	}
	c.load(rec.ID)
	return nil
}

// InitNode positions the cursor on the properties of node id as snapshot s
// sees it and reports whether the node exists at s. The relationships of the
// node are neither read nor validated ([record.Visibility.NodeProps]).
func (c *propertyCursor) InitNode(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("PropertyCursor.InitNode")
	if err := c.restart(ctx, s); err != nil {
		return false, err
	}
	if _, _, ok := record.NodeLocation(id); !ok {
		return false, nil
	}
	body, ok, err := c.k.vis.NodeProps(ctx, id, s, &c.vb)
	if err != nil || !ok {
		c.err = err
		return false, err
	}
	if err := c.fromNode(ctx, s, id, body, true); err != nil {
		return false, err
	}
	c.labels, c.hasLabels = body.Labels(), true
	return true, nil
}

// Labels appends the labels of the node [PropertyCursor.InitNode] read to dst, in
// ascending id order, and returns the extended slice: those of the version whose
// properties the cursor holds. A chained list is read once for each position. It
// fails with [ErrNoPosition] when the cursor was not positioned by InitNode on a
// node that exists.
func (c *propertyCursor) Labels(dst []uint32) ([]uint32, error) {
	c.inv.live("PropertyCursor.Labels")
	if !c.hasLabels {
		return dst, ErrNoPosition
	}
	if c.isCopy {
		return append(dst, c.copied...), nil
	}
	ref, chained := c.labels.Chain()
	if !chained {
		return c.labels.Append(dst), nil
	}
	if !c.chainRead {
		if c.snap.Ended() {
			return dst, graph.ErrViewClosed // nothing keeps the chain any more
		}
		b, err := c.k.labelChain(c.ctx, ref, c.owner, c.labels.Count(), c.chain[:0])
		c.chain = b
		if err != nil {
			return dst, err
		}
		c.chainRead = true
	}
	for i := 0; i < len(c.chain); i += 4 {
		dst = append(dst, binary.LittleEndian.Uint32(c.chain[i:]))
	}
	return dst, nil
}

// adopt is InitNode without a read: another cursor has just read the version of node id that s
// sees, and v is what it found, with labels in the place of its own when they are not nil. The
// cursor copies both.
func (c *propertyCursor) adopt(ctx context.Context, s mvcc.Snapshot, id uint64, v *nodeseam.Version, labels []uint32) error {
	c.inv.live("PropertyCursor.InitNode")
	if err := c.restart(ctx, s); err != nil {
		return err
	}
	c.keep(v.Props, false)
	c.load(id)
	if labels != nil {
		c.copied = append(c.copied[:0], labels...)
	} else {
		c.copied = v.Labels.Append(c.copied[:0])
	}
	c.isCopy, c.hasLabels = true, true
	return nil
}

// InitRel positions the cursor on the properties of relationship id as
// snapshot s sees it and reports whether the relationship exists at s.
func (c *propertyCursor) InitRel(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("PropertyCursor.InitRel")
	if err := c.restart(ctx, s); err != nil {
		return false, err
	}
	if _, _, ok := record.RelLocation(id); !ok {
		return false, nil
	}
	rec, ok, err := c.k.vis.Rel(ctx, id, s, &c.vb)
	if err != nil || !ok {
		c.err = err
		return false, err
	}
	if err := c.fromRel(ctx, s, rec, true); err != nil {
		return false, err
	}
	return true, nil
}

// Next advances to the next property in key order and reports whether there
// is one. It returns false at the end of the block and on a malformed entry
// (see Err). It allocates nothing.
func (c *propertyCursor) Next() bool {
	c.inv.live("PropertyCursor.Next")
	if c.inv.exhausted() || c.k == nil {
		return false
	}
	c.positioned = false
	if !c.ready || c.err != nil {
		c.inv.set(stateExhausted)
		return false
	}
	if !c.it.Next() {
		c.err = c.it.Err()
		c.inv.set(stateExhausted)
		return false
	}
	c.ent, c.positioned = c.it.Entry(), true
	c.inv.set(statePositioned)
	return true
}

// Rewind makes Next begin again with the first property of the version the cursor holds,
// which it does not read again. It does nothing for a cursor that holds none, or whose last
// positioning or iteration failed: Err still reports that.
func (c *propertyCursor) Rewind() {
	c.inv.live("PropertyCursor.Rewind")
	if !c.ready || c.err != nil {
		return
	}
	c.it, c.ent, c.positioned = record.NewPropIter(c.block), record.PropEntry{}, false
	c.inv.set(stateInitial)
}

// findProp is [record.FindProp] into the memory of a cursor, from where the last search stopped.
var findProp = readseam.Func[func([]byte, *readseam.PropPlace, uint32, *record.PropEntry) (bool, error)](readseam.PropFind)

// Find positions the cursor on the property of key and reports whether the
// version holds it. It does not move the iteration of Next. It allocates
// nothing.
func (c *propertyCursor) Find(key uint32) (bool, error) {
	c.inv.live("PropertyCursor.Find")
	if invariantsEnabled && c.inv.state() == statePositioned {
		c.inv.set(stateInitial) // an unfound key leaves no position
	}
	if !c.ready {
		if c.err != nil {
			return false, c.err
		}
		return false, ErrNoPosition
	}
	found, err := findProp(c.block, &c.at, key, &c.ent)
	c.positioned = found
	if found {
		c.inv.set(statePositioned)
	}
	return found, err
}

// Err returns the error that ended the last positioning or iteration, or
// nil.
func (c *propertyCursor) Err() error {
	c.inv.live("PropertyCursor.Err")
	return c.err
}

// Entry returns the current property as the block holds it. Its bytes alias the cursor and stay
// valid until it is re-positioned.
func (c *propertyCursor) Entry() record.PropEntry {
	c.inv.access("PropertyCursor.Entry")
	return c.ent
}

// Key returns the property-key token id of the current property.
func (c *propertyCursor) Key() uint32 {
	c.inv.access("PropertyCursor.Key")
	return c.ent.Key
}

// Kind returns the value kind of the current property.
func (c *propertyCursor) Kind() record.Kind {
	c.inv.access("PropertyCursor.Kind")
	return c.ent.Kind
}

// OutOfLine reports whether the current value is stored in an overflow chain;
// only [PropertyCursor.Value] reads it.
func (c *propertyCursor) OutOfLine() bool {
	c.inv.access("PropertyCursor.OutOfLine")
	return c.ent.OutOfLine
}

// Int64 returns the current value when it is an inline integer.
func (c *propertyCursor) Int64() (int64, bool) {
	c.inv.access("PropertyCursor.Int64")
	return c.ent.Int64()
}

// Float64 returns the current value when it is an inline float.
func (c *propertyCursor) Float64() (float64, bool) {
	c.inv.access("PropertyCursor.Float64")
	return c.ent.Float64()
}

// Bool returns the current value when it is an inline boolean.
func (c *propertyCursor) Bool() (val, ok bool) {
	c.inv.access("PropertyCursor.Bool")
	return c.ent.Bool()
}

// Text returns the content of the current value when it is an inline string
// or byte array. The bytes alias the cursor and stay valid until it is
// re-positioned.
func (c *propertyCursor) Text() ([]byte, bool) {
	c.inv.access("PropertyCursor.Text")
	return c.ent.Text()
}

// DateDays returns the day count of the current value when it is an inline
// Date.
func (c *propertyCursor) DateDays() (int64, bool) {
	c.inv.access("PropertyCursor.DateDays")
	return c.ent.DateDays()
}

// Value builds the current property value; an out-of-line value is read from
// its overflow chain. Strings and byte arrays are copied, so the value never
// aliases the cursor.
func (c *propertyCursor) Value() (value.PropertyValue, error) {
	c.inv.live("PropertyCursor.Value")
	if !c.positioned {
		return value.PropertyValue{}, ErrNoPosition
	}
	if c.ent.OutOfLine && c.snap.Ended() {
		return value.PropertyValue{}, graph.ErrViewClosed // nothing keeps the chain any more
	}
	return c.ent.Value(c.ctx, c.owner, c.k.chains)
}

// Close returns the cursor's state to the kernel's pool. Close is idempotent
// (under the gograph_invariants tag a second Close panics instead, and the state is not
// recycled: invariants.go).
func (h *PropertyCursor) Close() {
	c := h.propertyCursor
	if c == nil || c == closedPropertyCursor {
		return
	}
	c.inv.close("PropertyCursor.Close")
	c.reset(context.Background(), mvcc.Snapshot{})
	c.inv.set(stateClosed) // reset re-armed Initial
	c.ctx = nil
	c.own, c.block, c.chain = trimBuf(c.own, 1), nil, trimBuf(c.chain, 1)
	if !invariantsEnabled {
		h.propertyCursor = closedPropertyCursor
		c.k.propPool.Put(c)
	}
}
