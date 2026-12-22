package kernel

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PropertyCursor reads the properties of one node or relationship version
// (§8.4 property block), in ascending property-key order ([PropertyCursor.Next])
// or by key ([PropertyCursor.Find]). It is positioned from a [NodeCursor],
// [RelCursor] or [RelTraversalCursor] (their Properties methods), or directly
// with [PropertyCursor.InitNode] and [PropertyCursor.InitRel].
//
// The cursor holds its own copy of the property block, so it stays valid
// after the cursor it was positioned from moves. Inline values are read
// without allocating ([PropertyCursor.Int64], [PropertyCursor.Text], …);
// [PropertyCursor.Value] builds the value, reading an out-of-line one from
// its overflow chain.
//
// A PropertyCursor is owned by one goroutine and is not safe for concurrent
// use. It may be re-positioned any number of times; [PropertyCursor.Close]
// returns it to its kernel's pool.
type PropertyCursor struct {
	k   *Kernel
	inv cursorInv // invariant state (gograph_invariants); empty otherwise
	//nolint:containedctx // the context of the current positioning, used to read out-of-line values
	ctx   context.Context
	vb    record.VisBuffer
	block []byte
	it    record.PropIter
	ent   record.PropEntry
	err   error
	owner uint64

	ready      bool // a block is loaded
	positioned bool // ent is an entry of the block
	live       bool
}

// reset clears the cursor for a new positioning.
func (c *PropertyCursor) reset(ctx context.Context) {
	if invariantsEnabled {
		poison(c.block) // Text bytes are valid only until re-positioning
		c.inv.set(stateInitial)
	}
	c.ctx, c.err = ctx, nil
	c.ready, c.positioned = false, false
	c.ent = record.PropEntry{}
	c.it = record.NewPropIter(nil)
}

// load makes block, owned by record owner, the cursor's block.
func (c *PropertyCursor) load(owner uint64) {
	c.owner, c.ready = owner, true
	c.it = record.NewPropIter(c.block)
}

// fromNode positions the cursor on the property block of body, the body of a
// version of node id.
func (c *PropertyCursor) fromNode(ctx context.Context, id uint64, body *record.NodeBody) error {
	c.reset(ctx)
	if ref, chained := body.PropsChain(); chained {
		b, err := c.k.chains.ReadChain(ctx, ref, id, c.block[:0])
		c.block = b
		if err != nil {
			c.err = err
			return err
		}
	} else {
		c.block = append(c.block[:0], body.PropBlock()...)
	}
	c.load(id)
	return nil
}

// fromRel positions the cursor on the property block of the relationship
// version rec.
func (c *PropertyCursor) fromRel(ctx context.Context, rec *record.RelRecord) error {
	c.reset(ctx)
	if rec.PropsChain.Ptr.IsNull() {
		c.block = append(c.block[:0], rec.Props...)
	} else {
		b, err := rec.PropBlock(ctx, c.k.chains, c.block[:0])
		c.block = b
		if err != nil {
			c.err = err
			return err
		}
	}
	c.load(rec.ID)
	return nil
}

// InitNode positions the cursor on the properties of node id as snapshot s
// sees it and reports whether the node exists at s.
func (c *PropertyCursor) InitNode(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("PropertyCursor.InitNode")
	c.reset(ctx)
	if _, _, ok := record.NodeLocation(id); !ok {
		return false, nil
	}
	view, ok, err := c.k.vis.Node(ctx, id, s, &c.vb)
	if err != nil || !ok {
		c.err = err
		return false, err
	}
	body, err := view.Parse(c.k.entryBytes)
	if err != nil {
		c.err = err
		return false, err
	}
	if err := c.fromNode(ctx, id, &body); err != nil {
		return false, err
	}
	return true, nil
}

// InitRel positions the cursor on the properties of relationship id as
// snapshot s sees it and reports whether the relationship exists at s.
func (c *PropertyCursor) InitRel(ctx context.Context, s mvcc.Snapshot, id uint64) (bool, error) {
	c.inv.live("PropertyCursor.InitRel")
	c.reset(ctx)
	if _, _, ok := record.RelLocation(id); !ok {
		return false, nil
	}
	rec, ok, err := c.k.vis.Rel(ctx, id, s, &c.vb)
	if err != nil || !ok {
		c.err = err
		return false, err
	}
	if err := c.fromRel(ctx, rec); err != nil {
		return false, err
	}
	return true, nil
}

// Next advances to the next property in key order and reports whether there
// is one. It returns false at the end of the block and on a malformed entry
// (see Err). It allocates nothing.
func (c *PropertyCursor) Next() bool {
	c.inv.live("PropertyCursor.Next")
	if c.inv.exhausted() {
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

// Find positions the cursor on the property of key and reports whether the
// version holds it. It does not move the iteration of Next. It allocates
// nothing.
func (c *PropertyCursor) Find(key uint32) (bool, error) {
	c.inv.live("PropertyCursor.Find")
	if invariantsEnabled && c.inv.state() == statePositioned {
		c.inv.set(stateInitial) // an unfound key leaves no position
	}
	c.positioned = false
	if !c.ready {
		if c.err != nil {
			return false, c.err
		}
		return false, ErrNoPosition
	}
	e, found, err := record.FindProp(c.block, key)
	if err != nil {
		return false, err
	}
	if found {
		c.ent, c.positioned = e, true
		c.inv.set(statePositioned)
	}
	return found, nil
}

// Err returns the error that ended the last positioning or iteration, or
// nil.
func (c *PropertyCursor) Err() error {
	c.inv.live("PropertyCursor.Err")
	return c.err
}

// Key returns the property-key token id of the current property.
func (c *PropertyCursor) Key() uint32 {
	c.inv.access("PropertyCursor.Key")
	return c.ent.Key
}

// Kind returns the value kind of the current property.
func (c *PropertyCursor) Kind() record.Kind {
	c.inv.access("PropertyCursor.Kind")
	return c.ent.Kind
}

// OutOfLine reports whether the current value is stored in an overflow chain;
// only [PropertyCursor.Value] reads it.
func (c *PropertyCursor) OutOfLine() bool {
	c.inv.access("PropertyCursor.OutOfLine")
	return c.ent.OutOfLine
}

// Int64 returns the current value when it is an inline integer.
func (c *PropertyCursor) Int64() (int64, bool) {
	c.inv.access("PropertyCursor.Int64")
	return c.ent.Int64()
}

// Float64 returns the current value when it is an inline float.
func (c *PropertyCursor) Float64() (float64, bool) {
	c.inv.access("PropertyCursor.Float64")
	return c.ent.Float64()
}

// Bool returns the current value when it is an inline boolean.
func (c *PropertyCursor) Bool() (val, ok bool) {
	c.inv.access("PropertyCursor.Bool")
	return c.ent.Bool()
}

// Text returns the content of the current value when it is an inline string
// or byte array. The bytes alias the cursor and stay valid until it is
// re-positioned.
func (c *PropertyCursor) Text() ([]byte, bool) {
	c.inv.access("PropertyCursor.Text")
	return c.ent.Text()
}

// DateDays returns the day count of the current value when it is an inline
// Date.
func (c *PropertyCursor) DateDays() (int64, bool) {
	c.inv.access("PropertyCursor.DateDays")
	return c.ent.DateDays()
}

// Value builds the current property value; an out-of-line value is read from
// its overflow chain. Strings and byte arrays are copied, so the value never
// aliases the cursor.
func (c *PropertyCursor) Value() (value.PropertyValue, error) {
	c.inv.live("PropertyCursor.Value")
	if !c.positioned {
		return value.PropertyValue{}, ErrNoPosition
	}
	return c.ent.Value(c.ctx, c.owner, c.k.chains)
}

// Close returns the cursor to its kernel's pool. The cursor must not be used
// afterwards; Close is idempotent (under the gograph_invariants tag a second
// Close panics instead, and the cursor is not recycled: invariants.go).
func (c *PropertyCursor) Close() {
	c.inv.close("PropertyCursor.Close")
	if !c.live {
		return
	}
	c.reset(context.Background())
	c.inv.set(stateClosed) // reset re-armed Initial
	c.ctx = nil
	c.block = trimBuf(c.block, 1)
	c.live = false
	if !invariantsEnabled {
		c.k.propPool.Put(c)
	}
}
